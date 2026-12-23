package mobius

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jhalter/hotline"
)

type bannerSource struct {
	file, directory, url string
}

func sourceFromConfig(cfg *Config) bannerSource {
	return bannerSource{cfg.BannerFile, cfg.BannerDirectory, cfg.BannerURL}
}

// BannerReloader publishes images and their corresponding URL together.
type BannerReloader struct {
	server    *Server
	configDir string
	mu        sync.Mutex
	source    bannerSource
}

func NewBannerReloader(configDir string, server *Server) *BannerReloader {
	return &BannerReloader{server: server, configDir: configDir, source: sourceFromConfig(&server.Config)}
}

func (r *BannerReloader) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.load(r.source)
}

func (r *BannerReloader) ReloadConfig(cfg *Config) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.load(sourceFromConfig(cfg))
}

func (r *BannerReloader) load(src bannerSource) error {
	if src.directory != "" {
		dir := src.directory
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(r.configDir, dir)
		}
		images, err := r.loadDirectory(dir)
		if err == nil {
			r.publish(src, images)
			return nil
		}
		if src.file == "" {
			return fmt.Errorf("load banner directory: %w; BannerFile fallback is not configured", err)
		}
		r.server.Logger.Warn("Unable to load banner directory", "directory", dir, "err", err, "fallback", src.file)
	}

	if src.file == "" {
		return fmt.Errorf("no banner configured")
	}
	if !isBannerFilename(src.file) {
		return fmt.Errorf("BannerFile must have a .jpg, .jpeg, or .gif extension (got: %s)", src.file)
	}
	image, err := readBannerFile(path.Join(r.configDir, src.file))
	if err != nil {
		return err
	}
	r.publish(src, []BannerImage{image})
	return nil
}

// SetBanner installs the embedded fallback at startup.
func (r *BannerReloader) SetBanner(image BannerImage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publish(r.source, []BannerImage{image})
}

func (r *BannerReloader) publish(src bannerSource, images []BannerImage) {
	r.source = src
	s := r.server
	s.bannerMu.Lock()
	defer s.bannerMu.Unlock()
	s.bannerSource = &src
	if src.directory != "" {
		s.bannerPool = images
		s.banner = BannerImage{}
	} else {
		s.banner = images[0]
		s.bannerPool = nil
	}
}

const maxBannerSize = 262_140

func readBannerFile(filename string) (BannerImage, error) {
	file, err := os.Open(filename)
	if err != nil {
		return BannerImage{}, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxBannerSize+1))
	if err != nil {
		return BannerImage{}, err
	}
	if len(data) == 0 || len(data) > maxBannerSize {
		return BannerImage{}, fmt.Errorf("%s must contain 1 to %d bytes", filename, maxBannerSize)
	}
	return BannerImage{Data: data, TypeCode: hotline.FileTypeFromFilename(filename).TypeCode}, nil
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
		image, err := readBannerFile(filename)
		if err != nil {
			r.server.Logger.Warn("Skipping unusable banner", "file", filename, "err", err)
			continue
		}
		images = append(images, image)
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
	URL      string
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

// Banner pins a session to its original source and URL. Replacing bytes at
// the same single-file source still updates subsequent downloads.
func (cc *ClientConn) Banner() BannerImage {
	return cc.selectBanner(rand.IntN)
}

func (cc *ClientConn) selectBanner(intN func(int) int) BannerImage {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	s := cc.Server
	s.bannerMu.RLock()
	defer s.bannerMu.RUnlock()
	src := sourceFromConfig(&s.Config)
	if s.bannerSource != nil {
		src = *s.bannerSource
	}
	if cc.banner != nil && (src.directory != "" || src != cc.bannerSource) {
		return *cc.banner
	}
	selected := s.banner
	if src.directory != "" {
		if len(s.bannerPool) == 0 {
			return BannerImage{}
		}
		selected = s.bannerPool[intN(len(s.bannerPool))]
	}
	if selected.TypeCode != "" {
		selected.URL = src.url
		cc.banner, cc.bannerSource = &selected, src
	}
	return selected
}
