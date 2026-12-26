package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/index"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLess(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"2.0.0-rc1", "v2.0.0", true},
		{"v2.0.0", "v2.0.0-rc1", false},
		{"v2.0.0", "v2.0.0", false},
		{"2.0.0", "v2.0.1", true},
		{"v2.0.0-rc1", "v1.1.21", false},
		{"v2.0.0-rc1", "v2.0.0-rc2", true},
		{"v2.0.0-rc2", "v2.0.0-rc1", false},
		{"v2.0.0-rc2", "v2.0.0-rc2", false},
		{"v2.0.0-rc9", "v2.0.0-rc10", true},
		{"v2.0.0-rc10", "v2.0.0-rc9", false},
		{"v2.0.0-beta3", "v2.0.0-rc1", true},
		{"v2.0.0-rc2+b6f25e7", "v2.0.0-rc3", true},
		{"v2.0.0-rc3", "v2.1.0-rc1", true},
		{"v2.0.0-rc1+b6f25e7", "v2.0.0", true},
		{"v2.0.0+b6f25e7", "v2.0.1", true},
		{"dev", "v9.0.0", false},
	} {
		assert.Equal(t, c.want, Less(c.a, c.b), "%s < %s", c.a, c.b)
	}
}

// makeRelease writes a .tar.gz holding a fake rag-code-mcp that prints version,
// and its checksums.txt, into dir.
func makeRelease(t *testing.T, dir, version string) {
	t.Helper()
	script := []byte("#!/bin/sh\necho rag-code-mcp " + version + "\n")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range map[string][]byte{"rag-code-mcp": script, "README.md": []byte("x")} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}))
		_, err := tw.Write(body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	require.NoError(t, os.WriteFile(filepath.Join(dir, asset), buf.Bytes(), 0o644))
	sum := sha256.Sum256(buf.Bytes())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "checksums.txt"),
		fmt.Appendf(nil, "%s  %s\n", hex.EncodeToString(sum[:]), asset), 0o644))
}

func installed(t *testing.T) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "rag-code-mcp")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o755))
	return target
}

func skipWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake release binary is a shell script")
	}
}

func TestInstallFromDirectory(t *testing.T) {
	skipWindows(t)
	src, target := t.TempDir(), installed(t)
	makeRelease(t, src, "v2.1.0")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(target), ".rag-code-mcp-update-123"), []byte("killed half way"), 0o600))
	v, err := Install(context.Background(), src, target, "v2.0.0-rc1+b6f25e7")
	require.NoError(t, err)
	assert.Equal(t, "v2.1.0", v)
	body, _ := os.ReadFile(target)
	assert.Contains(t, string(body), "rag-code-mcp v2.1.0")
	left, _ := os.ReadDir(filepath.Dir(target))
	assert.Len(t, left, 1, "nothing of this update or of a killed one stays")
}

func TestInstallRefusesOlderOrSame(t *testing.T) {
	skipWindows(t)
	src, target := t.TempDir(), installed(t)
	makeRelease(t, src, "v2.0.0")
	for _, cur := range []string{"v2.0.0", "v2.1.0", "dev"} {
		v, err := Install(context.Background(), src, target, cur)
		require.NoError(t, err)
		assert.Empty(t, v, cur)
	}
	body, _ := os.ReadFile(target)
	assert.Equal(t, "old", string(body))
}

func TestInstallRejectsBadChecksum(t *testing.T) {
	skipWindows(t)
	src, target := t.TempDir(), installed(t)
	makeRelease(t, src, "v2.1.0")
	require.NoError(t, os.WriteFile(filepath.Join(src, "checksums.txt"),
		[]byte("0000  "+AssetName(runtime.GOOS, runtime.GOARCH)+"\n"), 0o644))
	_, err := Install(context.Background(), src, target, "v2.0.0")
	require.ErrorContains(t, err, "does not match")
	require.NoError(t, os.WriteFile(filepath.Join(src, "checksums.txt"), []byte("abc  other.tar.gz\n"), 0o644))
	_, err = Install(context.Background(), src, target, "v2.0.0")
	require.ErrorContains(t, err, "no line for")
	body, _ := os.ReadFile(target)
	assert.Equal(t, "old", string(body))
}

func TestInstallFromGitHubStyleRelease(t *testing.T) {
	skipWindows(t)
	files := t.TempDir()
	makeRelease(t, files, "v2.1.0")
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	tag := "v2.1.0"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest" {
			fmt.Fprintf(w, `{"tag_name":%q,"assets":[{"name":%q,"browser_download_url":"%s/%s"},{"name":"checksums.txt","browser_download_url":"%s/checksums.txt"}]}`,
				tag, asset, srv.URL, asset, srv.URL)
			return
		}
		http.ServeFile(w, r, filepath.Join(files, filepath.Base(r.URL.Path)))
	}))
	defer srv.Close()

	target := installed(t)
	v, err := Install(context.Background(), srv.URL+"/latest", target, "v2.0.0")
	require.NoError(t, err)
	assert.Equal(t, "v2.1.0", v)

	// An older tag is not downloaded at all.
	tag = "v1.1.21"
	target = installed(t)
	v, err = Install(context.Background(), srv.URL+"/latest", target, "v2.0.0")
	require.NoError(t, err)
	assert.Empty(t, v)
}

func TestRunSkipsWhileLocked(t *testing.T) {
	skipWindows(t)
	home := t.TempDir()
	t.Setenv("RAGCODE_HOME", home)
	src, target := t.TempDir(), installed(t)
	makeRelease(t, src, "v2.1.0")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "cache"), 0o755))
	unlock, err := index.LockFile(filepath.Join(home, "cache", "update.lock"))
	require.NoError(t, err)
	v, err := Run(context.Background(), src, target, "v2.0.0")
	require.ErrorIs(t, err, index.ErrLocked, "another process is updating")
	assert.Empty(t, v)
	unlock()
	v, err = Run(context.Background(), src, target, "v2.0.0")
	require.NoError(t, err)
	assert.Equal(t, "v2.1.0", v)
}

// The Windows archive is a zip; extract finds the .exe at its root.
func TestExtractZip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{"README.md": "x", "rag-code-mcp.exe": "MZbinary"} {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, _ = w.Write([]byte(body))
	}
	require.NoError(t, zw.Close())
	got, err := extract(buf.Bytes(), "rag-code-mcp_windows_amd64.zip", "rag-code-mcp.exe")
	require.NoError(t, err)
	assert.Equal(t, "MZbinary", string(got))
	_, err = extract(buf.Bytes(), "rag-code-mcp_windows_amd64.zip", "missing.exe")
	require.ErrorContains(t, err, "not found")
}

// On Windows the running binary is renamed to .old before the new one moves in.
func TestReplaceKeepsOldOnWindowsOnly(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "new"), filepath.Join(dir, "rag-code-mcp")
	require.NoError(t, os.WriteFile(src, []byte("new"), 0o755))
	require.NoError(t, os.WriteFile(dst, []byte("old"), 0o755))
	require.NoError(t, Replace(src, dst))
	body, _ := os.ReadFile(dst)
	assert.Equal(t, "new", string(body))
	_, err := os.Stat(dst + ".old")
	assert.Equal(t, runtime.GOOS == "windows", err == nil)
}

// Once the remembered binary is replaced (renamed over, as Install does),
// Replaced is true; a missing path clears the record.
func TestReplaced(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "rag-code-mcp")
	require.NoError(t, os.WriteFile(bin, []byte("old"), 0o755))
	Remember(bin)
	assert.False(t, Replaced())
	src := filepath.Join(dir, "new")
	require.NoError(t, os.WriteFile(src, []byte("new"), 0o755))
	require.NoError(t, Replace(src, bin))
	assert.True(t, Replaced())
	Remember(filepath.Join(dir, "missing"))
	assert.False(t, Replaced())
}

// A hyphen in build metadata does not make a stable version a pre-release.
func TestBuildMetadataHyphenIsNotPrerelease(t *testing.T) {
	skipWindows(t)
	source, target := t.TempDir(), installed(t)
	makeRelease(t, source, "v2.0.0")
	v, err := Install(context.Background(), source, target, "v2.0.0+build-123")
	if err != nil {
		t.Fatal(err)
	}
	if v != "" {
		t.Fatalf("installed %s over an equal stable version: build metadata was treated as a prerelease", v)
	}
}

func TestSourceFollowsPrereleasesOnlyFromAPrerelease(t *testing.T) {
	assert.Equal(t, GitHubReleases, Source("v2.0.0-rc2"))
	assert.Equal(t, GitHubReleases, Source("v2.0.0-rc2+b6f25e7"))
	assert.Equal(t, GitHubLatest, Source("v2.0.0"))
	assert.Equal(t, GitHubLatest, Source("v2.0.0+build-123"))
	assert.Equal(t, GitHubLatest, Source("dev"))
}

// releaseList serves a GitHub-style list of releases (/releases, newest
// created first, as GitHub orders it) and the files of the tag in files.
func releaseList(t *testing.T, files string, tags ...string) *httptest.Server {
	t.Helper()
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/releases" {
			http.ServeFile(w, r, filepath.Join(files, filepath.Base(r.URL.Path)))
			return
		}
		fmt.Fprint(w, "[")
		for i, tag := range tags {
			if i > 0 {
				fmt.Fprint(w, ",")
			}
			fmt.Fprintf(w, `{"tag_name":%q,"assets":[{"name":%q,"browser_download_url":"%s/%s"},{"name":"checksums.txt","browser_download_url":"%s/checksums.txt"}]}`,
				tag, asset, srv.URL, asset, srv.URL)
		}
		fmt.Fprint(w, "]")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A pre-release install reads the list of releases and takes the newest tag
// in it, pre-releases included, whatever the order of the list.
func TestInstallFromReleaseListTakesTheNewest(t *testing.T) {
	skipWindows(t)
	files := t.TempDir()
	makeRelease(t, files, "v2.0.0-rc3")
	srv := releaseList(t, files, "v1.1.22", "v2.0.0-rc3", "v2.0.0-rc2", "v1.1.21")

	target := installed(t)
	v, err := Install(context.Background(), srv.URL+"/releases", target, "v2.0.0-rc2")
	require.NoError(t, err)
	assert.Equal(t, "v2.0.0-rc3", v)
	body, _ := os.ReadFile(target)
	assert.Contains(t, string(body), "rag-code-mcp v2.0.0-rc3")

	// Nothing newer in the list: nothing is downloaded.
	target = installed(t)
	v, err = Install(context.Background(), srv.URL+"/releases", target, "v2.0.0-rc3")
	require.NoError(t, err)
	assert.Empty(t, v)
	body, _ = os.ReadFile(target)
	assert.Equal(t, "old", string(body))

	// An empty list is nothing newer, not an error.
	empty := releaseList(t, files)
	v, err = Install(context.Background(), empty.URL+"/releases", installed(t), "v2.0.0-rc2")
	require.NoError(t, err)
	assert.Empty(t, v)
}

// The final release ends the pre-releases of its version.
func TestInstallFromReleaseListTakesTheFinalOverItsPrereleases(t *testing.T) {
	skipWindows(t)
	files := t.TempDir()
	makeRelease(t, files, "v2.0.0")
	srv := releaseList(t, files, "v2.0.0", "v2.0.0-rc3", "v2.0.0-rc2")
	target := installed(t)
	v, err := Install(context.Background(), srv.URL+"/releases", target, "v2.0.0-rc3")
	require.NoError(t, err)
	assert.Equal(t, "v2.0.0", v)
}

// Latest caches the newest tag of a release list, as it does the tag of a
// single release.
func TestLatestReadsAReleaseList(t *testing.T) {
	t.Setenv("RAGCODE_HOME", t.TempDir())
	srv := releaseList(t, t.TempDir(), "v1.1.22", "v2.0.0-rc3", "v2.0.0-rc2")
	assert.Equal(t, "v2.0.0-rc3", Latest(context.Background(), srv.Client(), srv.URL+"/releases"))
	l, fresh := Cached(srv.URL + "/releases")
	assert.Equal(t, "v2.0.0-rc3", l)
	assert.True(t, fresh)
	l, fresh = Cached(GitHubLatest)
	assert.Empty(t, l, "a final release does not offer the pre-release that a pre-release server found")
	assert.False(t, fresh)
}

// Without a token GitHub takes 60 requests an hour from an address, which a
// whole office may share; "403 Forbidden" does not say that waiting helps.
func TestGetSaysWhenARequestLimitEnds(t *testing.T) {
	in := time.Now().Add(20 * time.Minute)
	clock := func(t time.Time) string { return t.Add(time.Minute - 1).Format("15:04 on 2 January") }
	const why = "127.0.0.1 refused the request because this internet address has sent too many in a short time; try again "
	reset := strconv.FormatInt(in.Unix(), 10)
	for _, tc := range []struct {
		name   string
		status int
		header map[string]string
		want   string // "" for the plain status
	}{
		{"limit used up", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, why + "after " + clock(time.Unix(in.Unix(), 0))},
		{"as 429", 429, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, why + "after " + clock(time.Unix(in.Unix(), 0))},
		{"Retry-After date", 429, map[string]string{"Retry-After": in.UTC().Format(http.TimeFormat)}, why + "after " + clock(time.Unix(in.Unix(), 0))},
		{"no time given", 403, map[string]string{"X-RateLimit-Remaining": "0"}, why + "later"},
		{"time in the past", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "5"}, why + "later"},
		{"another 403", 403, map[string]string{"X-RateLimit-Remaining": "12", "X-RateLimit-Reset": reset}, ""},
		{"another status", 503, map[string]string{"Retry-After": "60"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tc.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			want := tc.want
			if want == "" {
				want = fmt.Sprintf("%s returned %d %s", srv.URL, tc.status, http.StatusText(tc.status))
			}
			_, err := get(context.Background(), srv.Client(), srv.URL)
			assert.EqualError(t, err, want)
		})
	}
	h := http.Header{"Retry-After": {"90"}}
	assert.WithinDuration(t, time.Now().Add(90*time.Second), retryAt(h), 5*time.Second)
}

// The command ragcode is the server under a short name. It follows the binary
// through an update and takes the place of a link that leads elsewhere.
func TestLinkCommand(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, binaryName())
	require.NoError(t, os.WriteFile(bin, []byte("one"), 0o755))
	same := func() bool {
		a, err := os.Stat(CommandPath(bin))
		require.NoError(t, err)
		b, err := os.Stat(bin)
		require.NoError(t, err)
		return os.SameFile(a, b)
	}
	require.NoError(t, LinkCommand(bin))
	assert.True(t, same())
	require.NoError(t, LinkCommand(bin)) // nothing to do

	next := filepath.Join(dir, "next")
	require.NoError(t, os.WriteFile(next, []byte("two"), 0o755))
	require.NoError(t, Replace(next, bin))
	require.NoError(t, LinkCommand(bin))
	assert.True(t, same())
	b, err := os.ReadFile(CommandPath(bin))
	require.NoError(t, err)
	assert.Equal(t, "two", string(b))

	require.NoError(t, os.Remove(CommandPath(bin)))
	require.NoError(t, os.WriteFile(CommandPath(bin), []byte("old"), 0o755))
	require.NoError(t, LinkCommand(bin))
	assert.True(t, same())
	left, err := filepath.Glob(filepath.Join(dir, "*.new"))
	require.NoError(t, err)
	assert.Empty(t, left)
	assert.Error(t, LinkCommand(filepath.Join(dir, "none", "rag-code-mcp")))
}
