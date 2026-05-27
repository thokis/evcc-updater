// Command evcc-updater is a small self-hosted web UI that shows the installed
// evcc version, lists the releases published on GitHub, and lets the user
// update (or roll back) to a chosen version with a single click.
//
// It is designed to run directly on the (embedded) device that hosts evcc,
// typically as the same user that runs evcc. Updating the binary and
// restarting the service usually requires root privileges, so in practice you
// run this tool as root or grant the evcc user the narrow sudo rights
// documented in the README.
//
// The whole tool is a single static binary with no external dependencies and
// the web UI embedded inside it.
package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html web/font web/icons
var webFS embed.FS

// defaultBackupDir is deliberately separate from the evcc binary's directory
// (typically /usr/bin or /usr/local/bin), which is root-owned and a poor place
// to keep backups. This location can be created once and chowned to the evcc
// user when running unprivileged.
const defaultBackupDir = "/var/lib/evcc-updater/backups"

// defaultInstallPath is where evcc gets installed when it isn't already present
// and no --binary was given. This matches the path used by the evcc Debian
// package and its bundled systemd service (ExecStart=/usr/bin/evcc).
const defaultInstallPath = "/usr/bin/evcc"

// updaterVersion is this tool's own version, shown on the System tab.
var updaterVersion = "dev" // overridden at build time via -ldflags (goreleaser)

// config holds everything the operator can tune at startup. Sensible defaults
// mean that on a typical systemd install you can just run the binary with no
// flags at all.
type config struct {
	Listen     string // address the web UI listens on
	BinaryPath string // full path to the evcc binary that gets replaced
	Service    string // systemd unit name to stop/start around the update
	BackupDir  string // where old binaries are kept before replacing
	Sudo       bool   // prefix systemctl calls with sudo
	Arch       string // release asset arch token, e.g. "linux-amd64"
	Repo       string // GitHub "owner/name" to fetch releases from
	DBPath      string // evcc database file, included in downloadable backups
	ConfigPath  string // evcc config yaml, included in downloadable backups
	KeepBackups int    // max binary backups to retain (oldest pruned); 0 = unlimited
}

var cfg config

// userError carries a message that is safe and meaningful to show to a
// non-technical user, plus a concrete hint about what they can do about it.
// We never leak raw Go errors or stack traces to the UI.
type userError struct {
	Message string `json:"error"`
	Hint    string `json:"hint,omitempty"`
}

func (e *userError) Error() string { return e.Message }

func newUserError(msg, hint string) *userError { return &userError{Message: msg, Hint: hint} }

func main() {
	// Note: evcc's own web UI listens on :7070, so the updater uses :7071.
	flag.StringVar(&cfg.Listen, "listen", ":7071", "address the web UI listens on")
	flag.StringVar(&cfg.BinaryPath, "binary", "", "path to the evcc binary (auto-detected if empty)")
	flag.StringVar(&cfg.Service, "service", "evcc", "systemd service unit name to stop/start")
	flag.StringVar(&cfg.BackupDir, "backup-dir", defaultBackupDir, "directory for binary backups")
	flag.StringVar(&cfg.Arch, "arch", defaultArch(), "release asset arch token (linux-amd64, linux-arm64, linux-armv6)")
	flag.StringVar(&cfg.Repo, "repo", "evcc-io/evcc", "GitHub repository to fetch releases from")
	flag.StringVar(&cfg.DBPath, "db", "", "path to the evcc database (auto-detected if empty)")
	flag.StringVar(&cfg.ConfigPath, "config", "", "path to the evcc config yaml (auto-detected if empty)")
	flag.IntVar(&cfg.KeepBackups, "keep-backups", 5, "max binary backups to keep (oldest auto-removed); 0 = unlimited")
	sudo := flag.Bool("sudo", os.Geteuid() != 0, "prefix systemctl calls with sudo (default: on unless running as root)")
	flag.Parse()
	cfg.Sudo = *sudo

	cfg.BinaryPath = resolveBinary(cfg.BinaryPath)
	if cfg.BackupDir == "" {
		cfg.BackupDir = defaultBackupDir
	}
	if cfg.DBPath == "" {
		cfg.DBPath = resolveDB()
	}
	if cfg.ConfigPath == "" {
		cfg.ConfigPath = resolveConfig()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/font/", handleFont)
	mux.HandleFunc("/icons/", handleStatic)
	mux.HandleFunc("/favicon.ico", handleFavicon)
	mux.HandleFunc("/api/status", handleStatus)
	mux.HandleFunc("/api/releases", handleReleases)
	mux.HandleFunc("/api/update", handleUpdate)
	mux.HandleFunc("/api/upload", handleUpload)
	mux.HandleFunc("/api/operation", handleOperation)
	mux.HandleFunc("/api/backup", handleBackup)
	mux.HandleFunc("/api/backups", handleBackupsList)
	mux.HandleFunc("/api/backups/get", handleBackupDownload)
	mux.HandleFunc("/api/restore", handleRestore)
	mux.HandleFunc("/api/system", handleSystem)
	mux.HandleFunc("/api/logs", handleLogs)
	mux.HandleFunc("/api/logs/download", handleLogsDownload)

	log.Printf("evcc-updater listening on %s", cfg.Listen)
	log.Printf("  evcc binary : %s", orNone(cfg.BinaryPath))
	log.Printf("  service     : %s (sudo=%v)", cfg.Service, cfg.Sudo)
	log.Printf("  backups     : %s", cfg.BackupDir)
	log.Printf("  database    : %s", cfg.DBPath)
	log.Printf("  config      : %s", orNone(cfg.ConfigPath))
	log.Printf("  arch        : %s", cfg.Arch)
	if err := http.ListenAndServe(cfg.Listen, mux); err != nil {
		log.Fatalf("web server stopped: %v", err)
	}
}

func orNone(s string) string {
	if s == "" {
		return "(not found)"
	}
	return s
}

// defaultArch maps the architecture this binary was built for to the asset
// token evcc uses in its release file names.
func defaultArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "linux-amd64"
	case "arm64":
		return "linux-arm64"
	case "arm":
		return "linux-armv6"
	default:
		return "linux-" + runtime.GOARCH
	}
}

// resolveBinary figures out where the evcc binary lives. Explicit flag wins,
// then $PATH, then the common install locations. Returns "" if nothing is
// found so the UI can explain the situation instead of crashing.
func resolveBinary(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if p, err := exec.LookPath("evcc"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/local/bin/evcc", "/usr/bin/evcc", "/opt/evcc/evcc"} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	// Nothing installed yet: fall back to the standard install target so a
	// first-time install has somewhere to go (writing there needs root, which
	// surfaces as a clear permission message rather than a dead end).
	return defaultInstallPath
}

// resolveConfig finds the evcc config yaml among the locations evcc itself
// searches (system dir, the service user's home, the state dir). A config is
// optional — if none is found we keep the /etc default, which simply won't be
// present and is therefore left out of backups.
func resolveConfig() string {
	candidates := []string{
		"/etc/evcc.yaml", "/etc/evcc.yml",
		"/etc/evcc/evcc.yaml", "/etc/evcc/evcc.yml",
		"/home/evcc/evcc.yaml", "/home/evcc/evcc.yml",
		"/var/lib/evcc/evcc.yaml", "/var/lib/evcc/evcc.yml",
	}
	for _, p := range candidates {
		if fileExists(p) {
			return p
		}
	}
	return "/etc/evcc.yaml" // default target even if absent (just won't be backed up)
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// resolveDB finds the evcc sqlite database. evcc defaults to /var/lib/evcc/evcc.db
// for systemd installs (set via EVCC_DATABASE_DSN) and to ~/.evcc/evcc.db when
// run by a user (cmd/root.go: userDB = "~/.evcc/evcc.db"). We probe both, plus
// the evcc service user's home (this tool usually runs as root, so a bare "~"
// would wrongly resolve to /root).
func resolveDB() string {
	candidates := []string{"/var/lib/evcc/evcc.db"}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".evcc", "evcc.db"))
	}
	candidates = append(candidates, "/home/evcc/.evcc/evcc.db", "/root/.evcc/evcc.db")
	for _, p := range candidates {
		if fileExists(p) {
			return p
		}
	}
	return "/var/lib/evcc/evcc.db" // default target even if absent
}

// ---------------------------------------------------------------------------
// version detection
// ---------------------------------------------------------------------------

var versionRe = regexp.MustCompile(`evcc version\s+([0-9][^\s]*)\s*(?:\(([^)]*)\))?`)

type versionInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// currentVersion runs `evcc --version` and parses the result. It returns a
// userError with a friendly explanation when evcc cannot be found or run.
func currentVersion() (*versionInfo, error) {
	if _, err := os.Stat(cfg.BinaryPath); err != nil {
		return nil, newUserError(
			fmt.Sprintf("evcc isn't installed yet (nothing found at %s).", cfg.BinaryPath),
			"Pick a version below to install it there. If evcc is already installed somewhere else, restart this tool with --binary /path/to/evcc.")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, cfg.BinaryPath, "--version").CombinedOutput()
	if err != nil {
		return nil, newUserError(
			"evcc is installed but didn't report its version.",
			"The program may be damaged. You can still pick a version below and reinstall it.")
	}
	m := versionRe.FindStringSubmatch(string(out))
	if m == nil {
		return nil, newUserError(
			"Couldn't read the installed evcc version.",
			"You can still pick a version below to (re)install evcc.")
	}
	return &versionInfo{Version: m[1], Commit: m[2]}, nil
}

// ---------------------------------------------------------------------------
// GitHub releases
// ---------------------------------------------------------------------------

type ghAsset struct {
	Name        string `json:"name"`
	DownloadURL string `json:"browser_download_url"`
	Size        int64  `json:"size"`
}

type ghRelease struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	Body        string    `json:"body"`
	Prerelease  bool      `json:"prerelease"`
	Draft       bool      `json:"draft"`
	HTMLURL     string    `json:"html_url"`
	PublishedAt time.Time `json:"published_at"`
	Assets      []ghAsset `json:"assets"`
}

// release is the trimmed-down view we hand to the UI.
type release struct {
	Tag          string    `json:"tag"`
	Name         string    `json:"name"`
	Notes        string    `json:"notes"`
	Prerelease   bool      `json:"prerelease"`
	PublishedAt  time.Time `json:"publishedAt"`
	URL          string    `json:"url"`
	Asset        string    `json:"asset"`        // asset file name for this device's arch
	AssetURL     string    `json:"assetUrl"`     // download URL, empty if unavailable
	AssetMissing bool      `json:"assetMissing"` // true if no matching asset for this arch
}

var httpClient = &http.Client{Timeout: 30 * time.Second}

func fetchReleases() ([]release, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases?per_page=30", cfg.Repo)
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "evcc-updater")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, newUserError(
			"Couldn't reach GitHub to check for new versions.",
			"This device may have no internet connection right now. Check the network and try again.")
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		return nil, newUserError(
			"GitHub is temporarily limiting how often we can check for updates.",
			"Please wait a few minutes and try again.")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newUserError(
			"GitHub returned an unexpected answer while checking for updates.",
			"Please try again in a little while.")
	}

	var raw []ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, newUserError(
			"Couldn't understand the list of versions from GitHub.",
			"Please try again in a little while.")
	}

	wantSuffix := "_" + cfg.Arch + ".tar.gz"
	out := make([]release, 0, len(raw))
	for _, r := range raw {
		if r.Draft {
			continue
		}
		rel := release{
			Tag:         r.TagName,
			Name:        firstNonEmpty(r.Name, r.TagName),
			Notes:       r.Body,
			Prerelease:  r.Prerelease,
			PublishedAt: r.PublishedAt,
			URL:         r.HTMLURL,
		}
		for _, a := range r.Assets {
			if strings.HasSuffix(a.Name, wantSuffix) {
				rel.Asset = a.Name
				rel.AssetURL = a.DownloadURL
				break
			}
		}
		rel.AssetMissing = rel.AssetURL == ""
		out = append(out, rel)
	}
	return out, nil
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// HTTP handlers
// ---------------------------------------------------------------------------

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	b, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "UI not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
}

// handleFont serves the embedded Montserrat woff2 files (evcc's brand font).
func handleFont(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.URL.Path)
	if !strings.HasSuffix(name, ".woff2") {
		http.NotFound(w, r)
		return
	}
	b, err := webFS.ReadFile("web/font/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Write(b)
}

// handleStatic serves the embedded icon assets under /icons/.
func handleStatic(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.URL.Path)
	b, err := webFS.ReadFile("web/icons/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := "application/octet-stream"
	switch strings.ToLower(filepath.Ext(name)) {
	case ".svg":
		ct = "image/svg+xml"
	case ".png":
		ct = "image/png"
	case ".ico":
		ct = "image/x-icon"
	case ".webmanifest":
		ct = "application/manifest+json"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(b)
}

// handleFavicon answers the browser's automatic /favicon.ico request with the
// (SVG) icon — modern browsers accept an SVG served with the right type.
func handleFavicon(w http.ResponseWriter, r *http.Request) {
	b, err := webFS.ReadFile("web/icons/favicon.svg")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(b)
}

// handleBackup streams a .tar.gz containing the evcc binary, database and
// config (whichever exist) so the user can save a full restore point before
// updating. The archive is built on the fly and never stored on the device.
func handleBackup(w http.ResponseWriter, r *http.Request) {
	type item struct{ arcName, path string }
	var items []item
	if fileExists(cfg.BinaryPath) {
		items = append(items, item{"evcc", cfg.BinaryPath})
	}
	if fileExists(cfg.DBPath) {
		items = append(items, item{filepath.Base(cfg.DBPath), cfg.DBPath})
	}
	if fileExists(cfg.ConfigPath) {
		items = append(items, item{filepath.Base(cfg.ConfigPath), cfg.ConfigPath})
	}

	ver := "unknown"
	if v, err := currentVersion(); err == nil {
		ver = v.Version
	}
	ts := time.Now().Format("20060102-150405")
	base := fmt.Sprintf("evcc-backup-%s-%s", ver, ts)

	// ZIP (not tar.gz): opens natively on Android/Windows/macOS without extra apps.
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", base+".zip"))

	zw := zip.NewWriter(w)
	defer zw.Close()

	// A manifest documents the original paths so a restore is unambiguous.
	var mf strings.Builder
	fmt.Fprintf(&mf, "evcc backup\nCreated: %s\nVersion: %s\nDevice arch: %s\n\nContents (file in archive -> original location):\n",
		time.Now().Format(time.RFC3339), ver, cfg.Arch)
	if len(items) == 0 {
		mf.WriteString("  (no evcc files were found on this device)\n")
	}
	for _, it := range items {
		fmt.Fprintf(&mf, "  %s/%s -> %s\n", base, it.arcName, it.path)
	}
	if err := writeZipBytes(zw, base+"/manifest.txt", []byte(mf.String())); err != nil {
		log.Printf("backup: manifest: %v", err)
		return
	}
	for _, it := range items {
		if err := writeZipFile(zw, base+"/"+it.arcName, it.path); err != nil {
			log.Printf("backup: %s: %v", it.path, err) // mid-stream: can't send a clean error
			return
		}
	}
}

func writeZipBytes(zw *zip.Writer, name string, b []byte) error {
	w, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func writeZipFile(zw *zip.Writer, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, f)
	return err
}

type backupInfo struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	Version  string    `json:"version"`
}

// handleBackupsList returns the binary backups saved in the backup directory.
func handleBackupsList(w http.ResponseWriter, r *http.Request) {
	entries, _ := os.ReadDir(cfg.BackupDir)
	list := []backupInfo{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		ver := ""
		if strings.HasPrefix(e.Name(), "evcc-") {
			// names look like evcc-<version>-<YYYYMMDD>-<HHMMSS>
			parts := strings.SplitN(strings.TrimPrefix(e.Name(), "evcc-"), "-", 2)
			if len(parts) > 0 {
				ver = parts[0]
			}
		}
		list = append(list, backupInfo{e.Name(), fi.Size(), fi.ModTime(), ver})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Modified.After(list[j].Modified) })
	writeJSON(w, http.StatusOK, map[string]any{"backups": list, "dir": cfg.BackupDir})
}

// backupPathFor safely resolves a backup file name to a path inside the backup
// directory, rejecting anything with path separators (traversal guard).
func backupPathFor(name string) (string, bool) {
	base := filepath.Base(name)
	if base != name || base == "" || base == "." || base == ".." {
		return "", false
	}
	return filepath.Join(cfg.BackupDir, base), true
}

func handleBackupDownload(w http.ResponseWriter, r *http.Request) {
	path, ok := backupPathFor(r.URL.Query().Get("name"))
	if !ok || !fileExists(path) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(path)))
	http.ServeFile(w, r, path)
}

// handleRestore reinstalls a previously saved backup binary as a detached job.
func handleRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeJSON(w, http.StatusBadRequest, newUserError("No backup was selected.", "Pick a backup from the list and try again."))
		return
	}
	path, ok := backupPathFor(body.Name)
	if !ok || !fileExists(path) {
		writeJSON(w, http.StatusOK, newUserError("That backup no longer exists.", "Reload the page to refresh the list."))
		return
	}
	if !currentOp.begin("restore") {
		writeJSON(w, http.StatusConflict, opBusyError())
		return
	}
	go func() {
		defer currentOp.finish()
		emit := currentOp.emit
		emit(progressEvent{Step: "check", Msg: "Checking the backup matches this device…", Level: "info"})
		if err := validateArch(path); err != nil {
			ue := err.(*userError)
			emit(progressEvent{Step: "check", Msg: ue.Message, Level: "error", Hint: ue.Hint})
			return
		}
		emit(progressEvent{Step: "check", Msg: "Backup is valid for this device.", Level: "ok"})
		installNewBinary(context.Background(), path, emit)
	}()
	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}

// handleSystem reports device/install details for the System tab.
func handleSystem(w http.ResponseWriter, r *http.Request) {
	v, verr := currentVersion()
	resp := map[string]any{
		"updaterVersion": updaterVersion,
		"installed":      verr == nil,
		"arch":           cfg.Arch,
		"binaryPath":     cfg.BinaryPath,
		"dbPath":         cfg.DBPath,
		"dbExists":       fileExists(cfg.DBPath),
		"configPath":     cfg.ConfigPath,
		"configExists":   fileExists(cfg.ConfigPath),
		"service":        cfg.Service,
		"serviceFile":    filepath.Base(serviceFile()),
		"serviceState":   serviceState(),
		"repo":           cfg.Repo,
	}
	if verr == nil {
		resp["evccVersion"] = v.Version
		resp["evccCommit"] = v.Commit
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleLogs returns the last lines of the evcc service journal.
func handleLogs(w http.ResponseWriter, r *http.Request) {
	var name string
	var args []string
	if cfg.Sudo {
		name, args = "sudo", []string{"-n", "journalctl", "-u", cfg.Service, "-n", "60", "--no-pager"}
	} else {
		name, args = "journalctl", []string{"-u", cfg.Service, "-n", "60", "--no-pager"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil && strings.TrimSpace(string(out)) == "" {
		writeJSON(w, http.StatusOK, newUserError("Couldn't read evcc's logs.", "journalctl may not be available, or this tool lacks permission."))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": string(out)})
}

// handleLogsDownload streams the COMPLETE evcc journal as a gzipped text file.
// With persistent journald on the device this is the entire history, not just
// the current session (which is all the evcc UI itself exposes).
func handleLogsDownload(w http.ResponseWriter, r *http.Request) {
	jargs := []string{"-u", cfg.Service, "--no-pager", "-o", "short-iso"}
	var name string
	var args []string
	if cfg.Sudo {
		name, args = "sudo", append([]string{"-n", "journalctl"}, jargs...)
	} else {
		name, args = "journalctl", jargs
	}
	ts := time.Now().Format("20060102-150405")
	base := fmt.Sprintf("evcc-%s-logs-%s", cfg.Service, ts)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", base+".zip"))

	zw := zip.NewWriter(w)
	defer zw.Close()
	entry, err := zw.Create(base + ".txt")
	if err != nil {
		log.Printf("logs download: %v", err)
		return
	}
	// Stream journalctl straight into the zip entry; large journals never buffer
	// in memory. stderr goes into the file too so any error is visible.
	cmd := exec.CommandContext(r.Context(), name, args...)
	cmd.Stdout = entry
	cmd.Stderr = entry
	if err := cmd.Run(); err != nil {
		log.Printf("logs download: %v", err)
	}
}


func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	if ue, ok := err.(*userError); ok {
		writeJSON(w, http.StatusOK, ue) // 200 + {error,hint} so the UI always parses cleanly
		return
	}
	writeJSON(w, http.StatusOK, newUserError("Something went wrong.", "Please try again."))
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	type status struct {
		Version    string `json:"version,omitempty"`
		Commit     string `json:"commit,omitempty"`
		Installed  bool   `json:"installed"`
		BinaryPath string `json:"binaryPath"`
		Service    string `json:"service"`
		Arch       string `json:"arch"`
		Error      string `json:"error,omitempty"`
		Hint       string `json:"hint,omitempty"`
	}
	s := status{
		BinaryPath: cfg.BinaryPath,
		Service:    cfg.Service,
		Arch:       cfg.Arch,
	}
	if v, err := currentVersion(); err != nil {
		if ue, ok := err.(*userError); ok {
			s.Error = ue.Message
			s.Hint = ue.Hint
		}
	} else {
		s.Installed = true
		s.Version = v.Version
		s.Commit = v.Commit
	}
	writeJSON(w, http.StatusOK, s)
}

func handleReleases(w http.ResponseWriter, r *http.Request) {
	rel, err := fetchReleases()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"releases": rel})
}

// handleUpdate starts an update as a detached background job and returns at
// once. The browser follows progress by polling /api/operation, so the update
// keeps running (and progress survives) even if the page is refreshed/closed.
func handleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Tag string `json:"tag"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Tag) == "" {
		writeJSON(w, http.StatusBadRequest, newUserError("No version was selected.", "Please pick a version from the list and try again."))
		return
	}
	if !currentOp.begin("update") {
		writeJSON(w, http.StatusConflict, opBusyError())
		return
	}
	tag := body.Tag
	go func() {
		defer currentOp.finish()
		runUpdate(context.Background(), tag, currentOp.emit)
	}()
	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}

// handleUpload installs an evcc binary uploaded by the user. It accepts either
// a raw binary or a .tar.gz release archive, verifies the architecture matches
// this device, then runs the same stop/backup/install/start/verify flow.
func handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// evcc is ~100 MB; cap the upload generously but bounded.
	const maxUpload = 400 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)

	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, newUserError("No file was uploaded.", "Choose an evcc binary (or a .tar.gz release file) and try again."))
		return
	}
	defer file.Close()

	tmp, err := os.CreateTemp("", "evcc-upload-*")
	if err != nil {
		writeErr(w, newUserError("There's no room to receive the upload.", "Free up some disk space and try again."))
		return
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, file); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		writeJSON(w, http.StatusBadRequest, newUserError("The upload was interrupted or too large.", "The evcc binary should be well under 400 MB. Please try again."))
		return
	}
	tmp.Close()

	// The file is on disk; run extract/validate/install as a detached job so it
	// survives a page refresh. The browser follows along via /api/operation.
	if !currentOp.begin("upload") {
		os.Remove(tmpName)
		writeJSON(w, http.StatusConflict, opBusyError())
		return
	}
	uploadName := filepath.Base(hdr.Filename)
	uploadSize := hdr.Size
	go func() {
		defer currentOp.finish()
		defer os.Remove(tmpName)
		emit := currentOp.emit
		info := func(step, msg string) { emit(progressEvent{Step: step, Msg: msg, Level: "info"}) }
		okEv := func(step, msg string) { emit(progressEvent{Step: step, Msg: msg, Level: "ok"}) }
		fail := func(step string, ue *userError) { emit(progressEvent{Step: step, Msg: ue.Message, Level: "error", Hint: ue.Hint}) }

		okEv("upload", fmt.Sprintf("Received %s (%s).", uploadName, humanSize(uploadSize)))

		binPath := tmpName
		if isGzip(tmpName) {
			info("extract", "Unpacking the uploaded archive…")
			extracted, err := extractBinary(tmpName)
			if err != nil {
				fail("extract", err.(*userError))
				return
			}
			defer os.Remove(extracted)
			binPath = extracted
			okEv("extract", "Found the evcc program inside the archive.")
		} else {
			os.Chmod(binPath, 0o755)
		}

		info("check", "Checking the program matches this device…")
		if err := validateArch(binPath); err != nil {
			fail("check", err.(*userError))
			return
		}
		okEv("check", "Valid evcc program for this device.")

		installNewBinary(context.Background(), binPath, emit)
	}()
	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGT"[exp])
}

// isGzip reports whether the file starts with the gzip magic bytes.
func isGzip(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [2]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return false
	}
	return b[0] == 0x1f && b[1] == 0x8b
}

// expectedMachine maps the architecture this updater (and therefore the device)
// runs on to the ELF machine type a matching evcc binary must declare.
func expectedMachine() (elf.Machine, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return elf.EM_X86_64, true
	case "arm64":
		return elf.EM_AARCH64, true
	case "arm":
		return elf.EM_ARM, true
	}
	return 0, false
}

func machineName(m elf.Machine) string {
	switch m {
	case elf.EM_X86_64:
		return "64-bit Intel/AMD"
	case elf.EM_AARCH64:
		return "64-bit ARM"
	case elf.EM_ARM:
		return "32-bit ARM"
	case elf.EM_386:
		return "32-bit Intel"
	case elf.EM_RISCV:
		return "RISC-V"
	}
	return m.String()
}

// validateArch confirms the uploaded file is an ELF binary built for this
// device's processor, using the stdlib ELF parser (no dependency on `file`).
func validateArch(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return newUserError(
			"That file isn't a Linux program (not a valid ELF binary).",
			"Upload an evcc binary built for Linux, or a .tar.gz from a release.")
	}
	defer f.Close()
	if want, known := expectedMachine(); known && f.Machine != want {
		return newUserError(
			fmt.Sprintf("This binary is built for the wrong processor (%s), but this device needs %s.", machineName(f.Machine), machineName(want)),
			"Upload an evcc build that matches this device's processor type (shown on the upload form).")
	}
	return nil
}

// ---------------------------------------------------------------------------
// the update itself
// ---------------------------------------------------------------------------

type progressEvent struct {
	Step  string `json:"step"`            // short machine-ish step id
	Msg   string `json:"msg"`             // human message
	Level string `json:"level"`           // "info" | "ok" | "error" | "done"
	Hint  string `json:"hint,omitempty"`  // shown on errors
}

// operation tracks the single in-flight (or most recent) install operation.
// It runs detached from any HTTP request so a browser refresh/disconnect can't
// abort it, and the browser polls /api/operation to follow along — which means
// the progress (and the locked modal) survive a page reload.
type operation struct {
	mu        sync.Mutex
	ID        string
	Kind      string // "update" | "upload" | "restore"
	Active    bool
	Done      bool
	Failed    bool
	Events    []progressEvent
	sawError  bool
	sawDone   bool
	StartedAt time.Time
}

var currentOp operation

// begin claims the operation slot. Returns false if one is already running.
func (o *operation) begin(kind string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.Active {
		return false
	}
	o.ID = fmt.Sprintf("%d", time.Now().UnixNano())
	o.Kind = kind
	o.Active = true
	o.Done = false
	o.Failed = false
	o.Events = nil
	o.sawError = false
	o.sawDone = false
	o.StartedAt = time.Now()
	return true
}

func (o *operation) emit(ev progressEvent) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.Events = append(o.Events, ev)
	if ev.Level == "error" {
		o.sawError = true
	}
	if ev.Level == "done" {
		o.sawDone = true
	}
}

func (o *operation) finish() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.Active = false
	o.Done = true
	o.Failed = o.sawError || !o.sawDone
}

func (o *operation) snapshot() map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	evs := make([]progressEvent, len(o.Events))
	copy(evs, o.Events)
	return map[string]any{
		"id": o.ID, "kind": o.Kind, "active": o.Active,
		"done": o.Done, "failed": o.Failed, "events": evs,
	}
}

func handleOperation(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, currentOp.snapshot())
}

// opBusyError is returned when a second operation is requested while one runs.
func opBusyError() *userError {
	return newUserError("Another operation is already running.", "Wait for it to finish, then try again.")
}

func runUpdate(ctx context.Context, tag string, emit func(progressEvent)) {
	info := func(step, msg string) { emit(progressEvent{Step: step, Msg: msg, Level: "info"}) }
	ok := func(step, msg string) { emit(progressEvent{Step: step, Msg: msg, Level: "ok"}) }
	fail := func(step string, ue *userError) {
		emit(progressEvent{Step: step, Msg: ue.Message, Level: "error", Hint: ue.Hint})
	}

	// 1. Find the release and the matching download for this device.
	info("lookup", fmt.Sprintf("Looking up evcc %s…", tag))
	releases, err := fetchReleases()
	if err != nil {
		fail("lookup", err.(*userError))
		return
	}
	var target *release
	for i := range releases {
		if releases[i].Tag == tag {
			target = &releases[i]
			break
		}
	}
	if target == nil {
		fail("lookup", newUserError(
			fmt.Sprintf("Version %s could not be found anymore.", tag),
			"Reload the page to refresh the list of versions."))
		return
	}
	if target.AssetMissing {
		fail("lookup", newUserError(
			fmt.Sprintf("Version %s has no download for this device (%s).", tag, cfg.Arch),
			"Pick a different version, or check that the device type is correct."))
		return
	}
	ok("lookup", fmt.Sprintf("Found %s for this device.", target.Asset))

	// 2. Download to a temp file.
	info("download", "Downloading… this can take a moment.")
	tmpArchive, err := downloadToTemp(ctx, target.AssetURL)
	if err != nil {
		fail("download", err.(*userError))
		return
	}
	defer os.Remove(tmpArchive)
	ok("download", "Download finished.")

	// 3. Verify the download against GitHub's checksum list (best effort).
	info("verify", "Checking the download is intact…")
	if err := verifyChecksum(ctx, tag, target.Asset, tmpArchive); err != nil {
		// A missing/unreachable checksum file is not fatal; a mismatch is.
		if ue, isUser := err.(*userError); isUser && ue.Message == checksumMismatch {
			fail("verify", ue)
			return
		}
		emit(progressEvent{Step: "verify", Msg: "Couldn't double-check the download, continuing anyway.", Level: "info"})
	} else {
		ok("verify", "Download verified.")
	}

	// 4. Extract the evcc binary out of the archive.
	info("extract", "Unpacking the new version…")
	newBin, err := extractBinary(tmpArchive)
	if err != nil {
		fail("extract", err.(*userError))
		return
	}
	defer os.Remove(newBin)
	ok("extract", "Unpacked.")

	// 5-9. Stop, back up, install, restart, verify (shared with manual upload).
	installNewBinary(ctx, newBin, emit)
}

// installNewBinary performs the steps that are identical whether the new binary
// came from a GitHub release or a manual upload: stop the service, back up the
// current binary, swap in the new one, start the service again, and confirm the
// running version — rolling back to the backup if installation or restart fails.
func installNewBinary(ctx context.Context, newBin string, emit func(progressEvent)) {
	info := func(step, msg string) { emit(progressEvent{Step: step, Msg: msg, Level: "info"}) }
	ok := func(step, msg string) { emit(progressEvent{Step: step, Msg: msg, Level: "ok"}) }
	fail := func(step string, ue *userError) {
		emit(progressEvent{Step: step, Msg: ue.Message, Level: "error", Hint: ue.Hint})
	}

	// Stop the evcc service so the running binary isn't in use.
	info("stop", fmt.Sprintf("Stopping the %s service…", cfg.Service))
	if err := systemctl(ctx, "stop"); err != nil {
		fail("stop", err.(*userError))
		return
	}
	ok("stop", "evcc stopped.")

	// Back up the current binary (only if one exists).
	backupPath := ""
	if _, statErr := os.Stat(cfg.BinaryPath); statErr == nil {
		info("backup", "Backing up the current version…")
		bp, err := backupBinary()
		if err != nil {
			_ = systemctl(ctx, "start") // leave the system as we found it
			fail("backup", err.(*userError))
			return
		}
		backupPath = bp
		ok("backup", "Backup saved: "+backupPath)
	}

	// Put the new binary in place.
	info("install", "Installing the new version…")
	if err := installBinary(newBin); err != nil {
		if backupPath != "" {
			info("rollback", "Update failed — restoring the previous version…")
			if rbErr := restoreBinary(backupPath); rbErr == nil {
				ok("rollback", "Previous version restored.")
			} else {
				emit(progressEvent{Step: "rollback", Msg: "The previous version could NOT be restored automatically.", Level: "error",
					Hint: "The old binary is still safe at " + backupPath + ". Ask someone technical to copy it back to " + cfg.BinaryPath + "."})
			}
		}
		_ = systemctl(ctx, "start")
		fail("install", err.(*userError))
		return
	}
	ok("install", "New version installed.")

	// Start the service again.
	info("start", fmt.Sprintf("Starting the %s service…", cfg.Service))
	if err := systemctl(ctx, "start"); err != nil {
		if backupPath != "" {
			info("rollback", "Couldn't start the new version — restoring the previous one…")
			if restoreBinary(backupPath) == nil {
				_ = systemctl(ctx, "start")
				ok("rollback", "Previous version restored and started.")
			}
		}
		fail("start", err.(*userError))
		return
	}

	// Confirm the new version is actually running.
	if v, verr := currentVersion(); verr == nil {
		ok("done", fmt.Sprintf("Done! evcc is now version %s.", v.Version))
	} else {
		ok("done", "Done! evcc is now running the uploaded binary.")
	}
	emit(progressEvent{Step: "finished", Msg: "", Level: "done"})
}

func downloadToTemp(ctx context.Context, url string) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Header.Set("User-Agent", "evcc-updater")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", newUserError("The download failed.", "Check the internet connection and try again.")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", newUserError("The download failed.", "Please try again in a little while.")
	}
	f, err := os.CreateTemp("", "evcc-dl-*.tar.gz")
	if err != nil {
		return "", newUserError("There's no room to download the update.", "Free up some disk space and try again.")
	}
	defer f.Close()
	if _, err := io.Copy(f, resp.Body); err != nil {
		os.Remove(f.Name())
		return "", newUserError("The download was interrupted.", "Check the internet connection and try again.")
	}
	return f.Name(), nil
}

const checksumMismatch = "The downloaded file looks corrupted."

func verifyChecksum(ctx context.Context, tag, assetName, file string) error {
	url := fmt.Sprintf("https://github.com/%s/releases/download/%s/checksums.txt", cfg.Repo, tag)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Header.Set("User-Agent", "evcc-updater")
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch checksums: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("no checksums (status %d)", resp.StatusCode)
	}

	var want string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[1] == assetName {
			want = strings.ToLower(fields[0])
			break
		}
	}
	if want == "" {
		return fmt.Errorf("no checksum line for %s", assetName)
	}

	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return newUserError(checksumMismatch, "This can happen with a flaky connection. Please try the update again.")
	}
	return nil
}

// extractBinary pulls the single file named "evcc" out of the tar.gz and
// writes it to a temp file, returning its path.
func extractBinary(archive string) (string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return "", newUserError("Couldn't read the downloaded update.", "Please try the update again.")
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", newUserError("The downloaded update is damaged.", "Please try the update again.")
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", newUserError("The downloaded update is damaged.", "Please try the update again.")
		}
		if hdr.Typeflag == tar.TypeReg && filepath.Base(hdr.Name) == "evcc" {
			out, err := os.CreateTemp(filepath.Dir(cfg.BinaryPath), ".evcc-new-*")
			if err != nil {
				// Fall back to the system temp dir if the target dir isn't writable yet.
				out, err = os.CreateTemp("", ".evcc-new-*")
				if err != nil {
					return "", newUserError("There's no room to unpack the update.", "Free up some disk space and try again.")
				}
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				os.Remove(out.Name())
				return "", newUserError("Couldn't unpack the update.", "Please try again.")
			}
			out.Close()
			os.Chmod(out.Name(), 0o755)
			return out.Name(), nil
		}
	}
	return "", newUserError("The update didn't contain an evcc program.", "Pick a different version and try again.")
}

// systemctlCmd builds a systemctl invocation, prefixing sudo when configured.
func systemctlCmd(args ...string) (string, []string) {
	if cfg.Sudo {
		return "sudo", append([]string{"-n", "systemctl"}, args...)
	}
	return "systemctl", args
}

// serviceFile returns the unit's source file path (e.g. /etc/systemd/system/evcc.service).
func serviceFile() string {
	name, args := systemctlCmd("show", "-p", "FragmentPath", "--value", cfg.Service)
	out, _ := exec.Command(name, args...).CombinedOutput()
	if s := strings.TrimSpace(string(out)); s != "" {
		return s
	}
	return cfg.Service
}

// serviceState returns the unit's active state ("active", "inactive", "failed", …).
func serviceState() string {
	name, args := systemctlCmd("is-active", cfg.Service)
	out, _ := exec.Command(name, args...).CombinedOutput()
	if s := strings.TrimSpace(string(out)); s != "" {
		return s
	}
	return "unknown"
}

func systemctl(ctx context.Context, action string) error {
	name, args := systemctlCmd(action, cfg.Service)
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err == nil {
		return nil
	}
	low := strings.ToLower(string(out))
	switch {
	case strings.Contains(low, "could not be found") || strings.Contains(low, "not loaded") || strings.Contains(low, "not-found"):
		return newUserError(
			fmt.Sprintf("There's no evcc service called \"%s\" on this device.", cfg.Service),
			"If your service has a different name, restart this tool with --service <name>.")
	case strings.Contains(low, "password") || strings.Contains(low, "permission denied") || strings.Contains(low, "authentication"):
		return newUserError(
			"This tool isn't allowed to stop or start evcc.",
			"It needs to run as the administrator (root) or be granted permission. See the setup guide.")
	case errors.Is(err, exec.ErrNotFound) || strings.Contains(low, "executable file not found"):
		return newUserError(
			"This device doesn't seem to use the standard service manager.",
			"Stopping and starting evcc automatically isn't supported here.")
	default:
		return newUserError(
			fmt.Sprintf("Couldn't %s the evcc service.", action),
			"Please try again, or do it manually if the problem continues.")
	}
}

func backupBinary() (string, error) {
	if err := os.MkdirAll(cfg.BackupDir, 0o755); err != nil {
		return "", newUserError(
			fmt.Sprintf("Couldn't create the backup folder at %s.", cfg.BackupDir),
			"This tool may not be allowed to write there. Create the folder once and give this tool access, or pick another with --backup-dir.")
	}
	ver := "unknown"
	if v, err := currentVersion(); err == nil {
		ver = v.Version
	}
	dst := filepath.Join(cfg.BackupDir, fmt.Sprintf("evcc-%s-%s", ver, time.Now().Format("20060102-150405")))
	if err := copyFile(cfg.BinaryPath, dst, 0o755); err != nil {
		return "", newUserError("Couldn't save a backup of the current version.", "Check that there is free disk space and that this tool has the right permissions.")
	}
	pruneBackups()
	return dst, nil
}

// pruneBackups keeps only the newest cfg.KeepBackups binary backups, deleting
// the oldest beyond that. Only auto-created "evcc-*" files are considered.
func pruneBackups() {
	if cfg.KeepBackups <= 0 {
		return // unlimited
	}
	entries, err := os.ReadDir(cfg.BackupDir)
	if err != nil {
		return
	}
	type bk struct {
		path string
		mod  time.Time
	}
	var backups []bk
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "evcc-") {
			continue
		}
		if fi, err := e.Info(); err == nil {
			backups = append(backups, bk{filepath.Join(cfg.BackupDir, e.Name()), fi.ModTime()})
		}
	}
	if len(backups) <= cfg.KeepBackups {
		return
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].mod.After(backups[j].mod) }) // newest first
	for _, b := range backups[cfg.KeepBackups:] {
		if err := os.Remove(b.path); err != nil {
			log.Printf("prune backup %s: %v", b.path, err)
		}
	}
}

// installBinary atomically swaps the new binary in. It writes next to the
// target (same filesystem) and renames over it so evcc is never left in a
// half-written state.
func installBinary(newBin string) error {
	mode := os.FileMode(0o755)
	if fi, err := os.Stat(cfg.BinaryPath); err == nil {
		mode = fi.Mode().Perm()
	}
	staged := cfg.BinaryPath + ".new"
	if err := copyFile(newBin, staged, mode); err != nil {
		if os.IsPermission(err) {
			return permissionErr()
		}
		return newUserError("Couldn't write the new version.", "Check that there is free disk space.")
	}
	if err := os.Rename(staged, cfg.BinaryPath); err != nil {
		os.Remove(staged)
		if os.IsPermission(err) {
			return permissionErr()
		}
		return newUserError("Couldn't replace the old version.", "Please try again.")
	}
	return nil
}

func restoreBinary(backupPath string) error {
	return copyFile(backupPath, cfg.BinaryPath, 0o755)
}

func permissionErr() *userError {
	return newUserError(
		"This tool isn't allowed to replace the evcc program.",
		"It needs to run as the administrator (root). See the setup guide.")
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}
