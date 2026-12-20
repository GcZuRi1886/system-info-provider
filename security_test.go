package main

import (
	"bytes"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Smallest valid PNG header: enough for content sniffing
var pngData = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)

func TestSocketIsOwnerOnly(t *testing.T) {
	path, _ := startTestServer(t)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket mode %v, want 0600", perm)
	}
}

func TestPeerUIDIsOwnUser(t *testing.T) {
	a, b, err := unixPair(t)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	defer b.Close()
	uid, err := peerUID(a)
	if err != nil || uid != ownUID {
		t.Errorf("peerUID = %d, %v; want %d", uid, err, ownUID)
	}
}

func unixPair(t *testing.T) (net.Conn, net.Conn, error) {
	path := filepath.Join(t.TempDir(), "pair.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, nil, err
	}
	defer l.Close()
	client, err := net.Dial("unix", path)
	if err != nil {
		return nil, nil, err
	}
	server, err := l.Accept()
	return server, client, err
}

func TestSecondInstanceDoesNotStealSocket(t *testing.T) {
	path, _ := startTestServer(t)
	if l, err := connectToSocket(path); err == nil {
		l.Close()
		t.Fatal("second instance took over a live socket")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("live socket was removed: %v", err)
	}
}

func TestStaleSocketIsReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close() // leaves the file behind, like a crashed instance

	l2, err := connectToSocket(path)
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	l2.Close()
}

func TestNonSocketFileIsNotRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.sock")
	os.WriteFile(path, []byte("keep"), 0o600)
	if l, err := connectToSocket(path); err == nil {
		l.Close()
		t.Fatal("listened over a regular file")
	}
	if data, _ := os.ReadFile(path); string(data) != "keep" {
		t.Error("regular file at the socket path was removed")
	}
}

func TestFileArtMustBeAnImage(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "cover.png")
	secret := filepath.Join(dir, "id_ed25519")
	os.WriteFile(img, pngData, 0o600)
	os.WriteFile(secret, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n"), 0o600)

	if got := localArtPath("file://" + img); got != img {
		t.Errorf("image: got %q, want %q", got, img)
	}
	for _, u := range []string{"file://" + secret, "file://" + dir, "file:///nonexistent.png", "file://otherhost" + img} {
		if got := localArtPath(u); got != "" {
			t.Errorf("%s: got %q, want rejected", u, got)
		}
	}
}

func TestFetchArtValidatesDownloads(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cover.png":
			w.Write(pngData)
		case "/page":
			w.Write([]byte("<html>internal admin page</html>"))
		case "/huge":
			w.Write(pngData)
			w.Write(make([]byte, artMaxBytes))
		}
	}))
	defer srv.Close()

	if err := fetchArt(srv.URL+"/cover.png", artCachePath(srv.URL+"/cover.png")); err != nil {
		t.Errorf("image download failed: %v", err)
	}
	for _, p := range []string{"/page", "/huge"} {
		path := artCachePath(srv.URL + p)
		if err := fetchArt(srv.URL+p, path); err == nil {
			t.Errorf("%s: accepted", p)
		}
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s: stored in the cache", p)
		}
	}
	info, _ := os.Stat(artCacheDir())
	if info.Mode().Perm() != 0o700 {
		t.Errorf("cache dir mode %v, want 0700", info.Mode().Perm())
	}
}

func TestArtCacheDirAvoidsSharedTmp(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	if dir := artCacheDir(); strings.HasPrefix(dir, os.TempDir()) {
		t.Errorf("art cache in shared temp dir: %s", dir)
	}
}

func TestEnsurePrivateDirRejectsSymlink(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	os.Mkdir(target, 0o755)
	link := filepath.Join(base, "link")
	os.Symlink(target, link)
	if err := ensurePrivateDir(link); err == nil {
		t.Error("symlinked cache dir accepted")
	}
}

func TestLogFileIsPrivate(t *testing.T) {
	old := logPath
	logPath = filepath.Join(t.TempDir(), "state", "system-info-provider", "x.log")
	defer func() {
		logPath = old
		log.SetOutput(os.Stderr)
		log.SetPrefix("")
	}()
	os.MkdirAll(filepath.Dir(logPath), 0o755)
	os.WriteFile(logPath, nil, 0o644) // as created by older versions

	setupLogging("test")
	for path, want := range map[string]os.FileMode{logPath: 0o600, filepath.Dir(logPath): 0o700} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s: mode %v, want %v", path, info.Mode().Perm(), want)
		}
	}
}

func TestLogOutputStripsEscapes(t *testing.T) {
	var buf bytes.Buffer
	controlFilter{&buf}.Write([]byte("ssid \x1b]0;pwned\x07\x1b[2J\tend\n"))
	if got := buf.String(); strings.ContainsAny(got, "\x1b\x07") || !strings.HasSuffix(got, "\tend\n") {
		t.Errorf("got %q", got)
	}
}
