package mobius

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jhalter/go-hotline"
)

// BannerReloader loads local banner images independently of the file library's
// storage backend. A failed reload leaves the previous images in service.
type BannerReloader struct {
	server          *Server
	configDir       string
	bannerFile      string
	bannerDirectory string
	mu              sync.Mutex
}

func NewBannerReloader(configDir string, server *Server) *BannerReloader {
	return &BannerReloader{
		server: server, configDir: configDir,
		bannerFile: server.Config.BannerFile, bannerDirectory: server.Config.BannerDirectory,
	}
}

// Reload serializes loading and publication so overlapping reloads cannot
// publish an older read after a newer one.
func (r *BannerReloader) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.bannerDirectory == "" {
		data, err := os.ReadFile(path.Join(r.configDir, r.bannerFile))
		if err != nil {
			return err
		}
		r.server.SetBanner(data)
		return nil
	}

	dir := r.bannerDirectory
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(r.configDir, dir)
	}
	images, err := r.loadDirectory(dir)
	if err != nil {
		r.server.Logger.Warn("Unable to load banner directory", "directory", dir, "err", err, "fallback", r.bannerFile)
		if r.bannerFile == "" {
			return fmt.Errorf("load banner directory: %w; BannerFile fallback is not configured", err)
		}
		// Keep the existing BannerFile path semantics, including for fallback.
		data, fallbackErr := os.ReadFile(path.Join(r.configDir, r.bannerFile))
		if fallbackErr != nil {
			return fmt.Errorf("load banner directory: %w; BannerFile fallback: %w", err, fallbackErr)
		}
		images = []BannerImage{{Data: data, TypeCode: hotline.FileTypeFromFilename(r.bannerFile).TypeCode}}
	}
	r.server.SetBannerPool(images)
	return nil
}

func (r *BannerReloader) loadDirectory(dir string) ([]BannerImage, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var images []BannerImage
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || !entry.Type().IsRegular() || !isBannerFilename(entry.Name()) {
			continue
		}
		filename := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(filename)
		if err != nil {
			r.server.Logger.Warn("Skipping unreadable banner", "file", filename, "err", err)
			continue
		}
		if len(data) == 0 {
			r.server.Logger.Warn("Skipping empty banner", "file", filename)
			continue
		}
		images = append(images, BannerImage{Data: data, TypeCode: hotline.FileTypeFromFilename(entry.Name()).TypeCode})
	}
	if len(images) == 0 {
		return nil, fmt.Errorf("no usable .jpg, .jpeg, or .gif images in %s", dir)
	}
	return images, nil
}

func isBannerFilename(filename string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	return ext == ".jpg" || ext == ".jpeg" || ext == ".gif"
}

// BannerImage holds an image and its Hotline type code (JPEG or GIFf).
// Data returned by ClientConn.Banner is shared and must not be modified.
type BannerImage struct {
	Data     []byte
	TypeCode hotline.FourCC
}

// SetBannerPool atomically replaces the images available to new directory-mode
// sessions. It copies the input; existing sessions and transfers keep their images.
// Banner and SetBanner continue to manage the separate single-file banner.
func (s *Server) SetBannerPool(images []BannerImage) {
	pool := make([]BannerImage, len(images))
	for i, img := range images {
		pool[i] = BannerImage{Data: bytes.Clone(img.Data), TypeCode: img.TypeCode}
	}
	s.bannerMu.Lock()
	defer s.bannerMu.Unlock()
	s.bannerPool = pool
}

// Banner returns the current single-file banner, or selects a directory-mode
// banner once for this session. A directory fallback is pinned in the same way.
// Callers must not modify the returned Data.
func (cc *ClientConn) Banner() BannerImage {
	return cc.selectBanner(rand.IntN)
}

// selectBanner takes an index chooser so selection can be tested deterministically.
func (cc *ClientConn) selectBanner(intN func(int) int) BannerImage {
	if cc.Server.Config.BannerDirectory == "" {
		return BannerImage{
			Data:     cc.Server.Banner(),
			TypeCode: hotline.FileTypeFromFilename(cc.Server.Config.BannerFile).TypeCode,
		}
	}

	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cc.banner == nil {
		cc.Server.bannerMu.RLock()
		defer cc.Server.bannerMu.RUnlock()
		if len(cc.Server.bannerPool) == 0 {
			return BannerImage{}
		}
		selected := cc.Server.bannerPool[intN(len(cc.Server.bannerPool))]
		cc.banner = &selected
	}
	return *cc.banner
}
