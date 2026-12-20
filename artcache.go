package main

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	artDownloadTimeout = 10 * time.Second
	artMaxBytes        = 20 << 20
)

// Remote cover art (e.g. Spotify's https URLs) is downloaded so clients can
// read it as a local file. Only the current track's art is kept.
var artCache = struct {
	sync.Mutex
	downloading map[string]bool
}{downloading: map[string]bool{}}

// mediaRefresh asks the media listener to re-emit its state, e.g. once a
// cover has finished downloading
var mediaRefresh = make(chan struct{}, 1)

func artCacheDir() string {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		// Not the shared /tmp, where another user could plant the directory
		cache, err := os.UserCacheDir()
		if err != nil {
			return ""
		}
		base = cache
	}
	return filepath.Join(base, "system-info-provider", "art")
}

// ensurePrivateDir creates dir (mode 0700) and makes sure it is a real
// directory owned by this user, not a symlink or someone else's directory
func ensurePrivateDir(dir string) error {
	if dir == "" {
		return errors.New("no directory for the art cache")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("%s is not a directory owned by this user", dir)
	}
	if info.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// isImageFile reports whether path is a regular file whose content looks like
// an image. Players set the art URL, so without this check any program on the
// session bus could point clients at an arbitrary file, like a private key.
func isImageFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	return isImageData(head[:n])
}

func isImageData(head []byte) bool {
	return strings.HasPrefix(http.DetectContentType(head), "image/")
}

func artCachePath(artURL string) string {
	sum := sha1.Sum([]byte(artURL))
	return filepath.Join(artCacheDir(), hex.EncodeToString(sum[:]))
}

// localArtPath returns a local file for artURL: the file itself for file://
// URLs, the cached download for http(s) URLs. A missing download is started in
// the background and "" returned until it is done.
func localArtPath(artURL string) string {
	u, err := url.Parse(artURL)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "file":
		if u.Host != "" && u.Host != "localhost" {
			return ""
		}
		if !isImageFile(u.Path) {
			return ""
		}
		return u.Path
	case "http", "https":
	default:
		return ""
	}

	if artCacheDir() == "" {
		return ""
	}
	path := artCachePath(artURL)
	if _, err := os.Stat(path); err == nil {
		return path
	}

	artCache.Lock()
	defer artCache.Unlock()
	if !artCache.downloading[artURL] {
		artCache.downloading[artURL] = true
		go downloadArt(artURL, path)
	}
	return ""
}

func downloadArt(artURL, path string) {
	defer func() {
		artCache.Lock()
		delete(artCache.downloading, artURL)
		artCache.Unlock()
	}()

	if err := fetchArt(artURL, path); err != nil {
		log.Printf("Media: art download failed: %v", err)
		return
	}
	// Non-blocking: one pending refresh is enough
	select {
	case mediaRefresh <- struct{}{}:
	default:
	}
}

func fetchArt(artURL, path string) error {
	dir := filepath.Dir(path)
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}

	client := http.Client{Timeout: artDownloadTimeout}
	resp, err := client.Get(artURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", artURL, resp.Status)
	}

	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	// One byte past the limit tells a too large file from one that fits
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, artMaxBytes+1))
	if err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if n > artMaxBytes {
		return fmt.Errorf("%s: larger than %d bytes", artURL, artMaxBytes)
	}
	if !isImageFile(tmp.Name()) {
		return fmt.Errorf("%s: not an image", artURL)
	}

	// Drop the previous track's art, then move the new one in place
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".download-") {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return os.Rename(tmp.Name(), path)
}
