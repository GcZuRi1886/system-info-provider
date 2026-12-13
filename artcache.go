package main

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = os.TempDir()
	}
	return filepath.Join(runtimeDir, "system-info-provider", "art")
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
		return u.Path
	case "http", "https":
	default:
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
	if err := os.MkdirAll(dir, 0o700); err != nil {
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
	if _, err := io.Copy(tmp, io.LimitReader(resp.Body, artMaxBytes)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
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
