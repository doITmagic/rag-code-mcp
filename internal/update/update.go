// Package update finds newer rag-code-mcp releases and installs them over
// the installed binary: the release check of rag_server_info and the
// automatic update of the server.
package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/internal/config"
)

// GitHubLatest is the GitHub API endpoint of the latest (non pre-release) release.
const GitHubLatest = "https://api.github.com/repos/doITmagic/rag-code-mcp/releases/latest"

// GitHubReleases is the GitHub API endpoint listing the last releases,
// pre-releases included.
const GitHubReleases = "https://api.github.com/repos/doITmagic/rag-code-mcp/releases?per_page=20"

// Source is the GitHub endpoint a server of version current updates from. A
// pre-release follows the pre-releases, so its testers run the last one and
// report on current code; a final release takes final releases only.
func Source(current string) string {
	if _, pre, ok := parseVersion(current); ok && pre != "" {
		return GitHubReleases
	}
	return GitHubLatest
}

const maxArchive = 256 << 20 // a release archive is ~40 MB

type cache struct {
	Latest    string    `json:"latest"`
	CheckedAt time.Time `json:"checked_at"`
	Source    string    `json:"source"` // the URL asked: a pre-release and a final release ask different ones
}

type release struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

// started is the installed binary this process runs, as it was at start.
var started struct {
	path string
	fi   os.FileInfo
}

// Remember records path as the binary this process started from (a missing
// path clears it). Call it once, before serving.
func Remember(path string) {
	started.path, started.fi = path, nil
	if fi, err := os.Stat(path); err == nil {
		started.fi = fi
	}
}

// Replaced reports whether the remembered binary was replaced since the
// start (by an update or a reinstall): this process still runs the old one.
func Replaced() bool {
	if started.fi == nil {
		return false
	}
	fi, err := os.Stat(started.path)
	return err == nil && (!os.SameFile(fi, started.fi) || !fi.ModTime().Equal(started.fi.ModTime()))
}

// RestartNote is the sentence tool answers carry once Replaced is true.
const RestartNote = "RagCode was updated on disk: restart this MCP server to use the new version (Claude Code: /mcp, then reconnect ragcode)"

// Cached returns the release tag of the last check of url ("" when it failed or
// never ran) and whether that check is fresh: under a day old, or under an
// hour for a failed one.
func Cached(url string) (latest string, fresh bool) {
	var ch cache
	data, err := os.ReadFile(filepath.Join(config.HomeDir(), "cache", "update.json"))
	if err != nil || json.Unmarshal(data, &ch) != nil || ch.CheckedAt.IsZero() || ch.Source != url {
		return "", false
	}
	ttl := 24 * time.Hour
	if ch.Latest == "" {
		ttl = time.Hour
	}
	return ch.Latest, time.Since(ch.CheckedAt) < ttl
}

// Latest returns the latest release tag at url, from HomeDir()/cache/update.json
// when checked in the last 24 h (1 h after a failed check, cached with an
// empty tag), otherwise from url. "" means unknown.
func Latest(ctx context.Context, c *http.Client, url string) string {
	path := filepath.Join(config.HomeDir(), "cache", "update.json")
	if l, fresh := Cached(url); fresh {
		return l
	}
	rel, err := newest(ctx, c, url)
	if err != nil {
		rel.TagName = ""
	}
	// A canceled request says nothing about the release; don't cache it.
	if ctx.Err() == nil {
		data, _ := json.Marshal(cache{Latest: rel.TagName, CheckedAt: time.Now(), Source: url})
		_ = index.WriteAtomic(path, data)
	}
	return rel.TagName
}

// parseVersion splits a "v1.2.3-rc1+build"-style tag into its numbers and its
// pre-release name ("" for a final release); ok is false for anything else
// (a dev build).
func parseVersion(s string) (v [3]int, pre string, ok bool) {
	s, _, _ = strings.Cut(strings.TrimPrefix(s, "v"), "+") // build metadata may hold a hyphen: v2.0.0+build-123
	s, pre, _ = strings.Cut(s, "-")
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, "", false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return v, "", false
		}
		v[i] = n
	}
	return v, pre, true
}

// Less reports a < b for "v1.2.3"-style tags; a pre-release is older than
// its final release, and two pre-releases of one version are ordered by name
// with their numbers as numbers (rc2 < rc10); anything unparsable (dev
// builds) is never considered outdated.
func Less(a, b string) bool {
	x, preA, okA := parseVersion(a)
	y, preB, okB := parseVersion(b)
	if !okA || !okB {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	if preA == "" || preB == "" {
		return preA != "" && preB == ""
	}
	return natLess(preA, preB)
}

// natLess orders two names with their runs of digits as numbers.
func natLess(a, b string) bool {
	digits := func(s string) int {
		n := 0
		for n < len(s) && s[n] >= '0' && s[n] <= '9' {
			n++
		}
		return n
	}
	for a != "" && b != "" {
		if na, nb := digits(a), digits(b); na > 0 && nb > 0 {
			x, _ := strconv.Atoi(a[:na])
			y, _ := strconv.Atoi(b[:nb])
			if x != y {
				return x < y
			}
			a, b = a[na:], b[nb:]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return a == "" && b != ""
}

// Run installs a newer release from source over target, holding
// HomeDir()/cache/update.lock so concurrent servers do not race. It returns
// the installed version, or "" when there is nothing newer; index.ErrLocked
// when another process holds the lock, since nothing was checked then.
func Run(ctx context.Context, source, target, current string) (string, error) {
	lockPath := filepath.Join(config.HomeDir(), "cache", "update.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return "", err
	}
	unlock, err := index.LockFile(lockPath)
	if err != nil {
		return "", err
	}
	defer unlock()
	return Install(ctx, source, target, current)
}

// Install puts the rag-code-mcp of a newer release at target. source is a
// GitHub latest-release or release-list API URL (or a server answering the
// same JSON), or a directory holding the release archive and checksums.txt. The archive must
// match its SHA-256 in checksums.txt, and the extracted binary must run and
// report a version newer than current (`-version`); otherwise target is left
// alone. It returns the installed version, or "" when source has nothing newer.
func Install(ctx context.Context, source, target, current string) (string, error) {
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	archive, sums, err := fetch(ctx, source, asset, current)
	if err != nil || archive == nil {
		return "", err
	}
	if err := verify(archive, sums, asset); err != nil {
		return "", err
	}
	bin, err := extract(archive, asset, binaryName())
	if err != nil {
		return "", err
	}
	// What an update killed before its defer ran left behind: 40 MB each time.
	old, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".rag-code-mcp-update-*"))
	for _, f := range old {
		_ = os.Remove(f)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".rag-code-mcp-update-*"+filepath.Ext(target))
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(bin)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err != nil {
		return "", err
	}
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, tmp.Name(), "-version").Output()
	if err != nil {
		return "", fmt.Errorf("update: new binary does not run: %w", err)
	}
	v := strings.TrimPrefix(strings.TrimSpace(string(out)), "rag-code-mcp ")
	if !Less(current, v) {
		return "", nil // also refuses a downgrade
	}
	if err := Replace(tmp.Name(), target); err != nil {
		return "", err
	}
	return v, nil
}

// AssetName is the release archive of a platform, as goreleaser names it.
func AssetName(goos, goarch string) string {
	if goos == "windows" {
		return "rag-code-mcp_" + goos + "_" + goarch + ".zip"
	}
	return "rag-code-mcp_" + goos + "_" + goarch + ".tar.gz"
}

func binaryName() string {
	if runtime.GOOS == "windows" {
		return "rag-code-mcp.exe"
	}
	return "rag-code-mcp"
}

// fetch returns the archive and checksums.txt from source; nil archive when
// a GitHub-style source has no newer tag than current.
func fetch(ctx context.Context, source, asset, current string) (archive, sums []byte, err error) {
	if fi, err := os.Stat(source); err == nil && fi.IsDir() {
		if archive, err = os.ReadFile(filepath.Join(source, asset)); err != nil {
			return nil, nil, fmt.Errorf("update: %w", err)
		}
		if sums, err = os.ReadFile(filepath.Join(source, "checksums.txt")); err != nil {
			return nil, nil, fmt.Errorf("update: %w", err)
		}
		return archive, sums, nil
	}
	c := &http.Client{Timeout: 5 * time.Minute}
	rel, err := newest(ctx, c, source)
	if err != nil {
		return nil, nil, fmt.Errorf("update: %w", err)
	}
	if !Less(current, rel.TagName) {
		return nil, nil, nil
	}
	urls := map[string]string{}
	for _, a := range rel.Assets {
		urls[a.Name] = a.URL
	}
	if urls[asset] == "" || urls["checksums.txt"] == "" {
		return nil, nil, fmt.Errorf("update: release %s has no %s or checksums.txt", rel.TagName, asset)
	}
	if archive, err = get(ctx, c, urls[asset]); err != nil {
		return nil, nil, err
	}
	if sums, err = get(ctx, c, urls["checksums.txt"]); err != nil {
		return nil, nil, err
	}
	return archive, sums, nil
}

func verify(archive, sums []byte, asset string) error {
	got := sha256.Sum256(archive)
	for line := range strings.SplitSeq(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == asset {
			if !strings.EqualFold(f[0], hex.EncodeToString(got[:])) {
				return fmt.Errorf("update: %s does not match checksums.txt", asset)
			}
			return nil
		}
	}
	return fmt.Errorf("update: checksums.txt has no line for %s", asset)
}

// extract returns the file named bin at the root of a .tar.gz or .zip.
func extract(archive []byte, asset, bin string) ([]byte, error) {
	if strings.HasSuffix(asset, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, fmt.Errorf("update: %w", err)
		}
		for _, f := range zr.File {
			if filepath.Base(f.Name) == bin && !f.FileInfo().IsDir() {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return io.ReadAll(io.LimitReader(rc, maxArchive))
			}
		}
	} else {
		gz, err := gzip.NewReader(bytes.NewReader(archive))
		if err != nil {
			return nil, fmt.Errorf("update: %w", err)
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("update: %w", err)
			}
			if filepath.Base(h.Name) == bin && h.Typeflag == tar.TypeReg {
				return io.ReadAll(io.LimitReader(tr, maxArchive))
			}
		}
	}
	return nil, fmt.Errorf("update: %s not found in %s", bin, asset)
}

// Replace moves src over dst. Windows cannot overwrite a running binary but
// can rename it, so the old one moves to dst.old first.
func Replace(src, dst string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(src, dst)
	}
	old := dst + ".old"
	_ = os.Remove(old)
	if err := os.Rename(dst, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		_ = os.Rename(old, dst)
		return err
	}
	return nil
}

// CommandPath is the command ragcode next to the server binary bin.
func CommandPath(bin string) string {
	name := "ragcode"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(bin), name)
}

// LinkCommand makes CommandPath(bin) the same program as bin: a symlink, or a
// hard link on Windows, where a symlink needs special rights. The hard link
// keeps the old program after an update, so every server start calls this.
func LinkCommand(bin string) error {
	link := CommandPath(bin)
	want, err := os.Stat(bin)
	if err != nil {
		return err
	}
	if have, err := os.Stat(link); err == nil && os.SameFile(have, want) {
		return nil
	}
	tmp := fmt.Sprintf("%s.%d.new", link, os.Getpid()) // several servers may start at once
	_ = os.Remove(tmp)
	if runtime.GOOS == "windows" {
		err = os.Link(bin, tmp)
	} else {
		err = os.Symlink(filepath.Base(bin), tmp)
	}
	if err != nil {
		return err
	}
	if err := Replace(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// newest returns the release url answers: the one of a latest-release
// endpoint, or the newest of a list of releases (tags that are not versions
// are skipped; an empty list is a release without a tag).
func newest(ctx context.Context, c *http.Client, url string) (release, error) {
	var rel release
	body, err := get(ctx, c, url)
	if err != nil {
		return rel, err
	}
	if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
		return rel, json.Unmarshal(body, &rel)
	}
	var list []release
	if err := json.Unmarshal(body, &list); err != nil {
		return rel, err
	}
	for _, r := range list {
		if _, _, ok := parseVersion(r.TagName); ok && (rel.TagName == "" || Less(rel.TagName, r.TagName)) {
			rel = r
		}
	}
	return rel, nil
}

// limited reports whether resp refuses a client that sent too many requests:
// GitHub takes 60 an hour from an address without a token.
func limited(resp *http.Response) bool {
	return (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) &&
		(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "")
}

// retryAt is when a limited client may ask again, zero when h does not say.
func retryAt(h http.Header) time.Time {
	after := h.Get("Retry-After")
	if s, err := strconv.Atoi(after); err == nil {
		return time.Now().Add(time.Duration(s) * time.Second)
	}
	if t, err := http.ParseTime(after); err == nil {
		return t.Local()
	}
	if s, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		return time.Unix(s, 0)
	}
	return time.Time{}
}

func get(ctx context.Context, c *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if limited(resp) {
		when := "later"
		if t := retryAt(resp.Header); time.Until(t) > 0 {
			when = "after " + t.Add(time.Minute-1).Format("15:04 on 2 January") // rounded up to the minute
		}
		return nil, fmt.Errorf("%s refused the request because this internet address has sent too many in a short time; try again %s", req.URL.Hostname(), when)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxArchive))
}
