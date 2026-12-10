// Package image opens OCI container images for nyanvm: an image layout
// directory, an image archive (OCI, or docker save's) or a registry
// reference, picking the linux/arm64 image of a multi-platform index.
package image

import (
	"archive/tar"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/cache"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// Platform is the platform nyanvm runs.
var Platform = v1.Platform{OS: "linux", Architecture: "arm64"}

// Image is an opened container image.
type Image struct {
	img v1.Image
	cfg *v1.ConfigFile
}

// Open opens ref:
//
//	oci:DIR[@DIGEST]       an OCI image layout directory
//	oci-archive:FILE       an OCI image layout in a tar archive
//	docker-archive:FILE    docker save's archive
//	DIR or FILE            either of the above, by what it contains
//	anything else          a registry reference (python:3.14-trixie),
//	                       pulled with the Docker credentials, layers
//	                       cached in cacheDir
func Open(ref, cacheDir string) (*Image, error) {
	img, err := open(ref, cacheDir)
	if err != nil {
		return nil, fmt.Errorf("image %s: %w", ref, err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("image %s: config: %w", ref, err)
	}
	if cfg.OS != "" && cfg.OS != Platform.OS || cfg.Architecture != "" && cfg.Architecture != Platform.Architecture {
		return nil, fmt.Errorf("image %s is %s/%s, not %s/%s", ref, cfg.OS, cfg.Architecture, Platform.OS, Platform.Architecture)
	}
	return &Image{img: img, cfg: cfg}, nil
}

func open(ref, cacheDir string) (v1.Image, error) {
	kind, path, ok := strings.Cut(ref, ":")
	switch {
	case ok && kind == "oci":
		dir, digest, _ := strings.Cut(path, "@")
		return fromLayout(dir, digest)
	case ok && kind == "oci-archive":
		return fromOCIArchive(path, cacheDir)
	case ok && kind == "docker-archive":
		return tarball.ImageFromPath(path, nil)
	}
	if st, err := os.Stat(ref); err == nil {
		if st.IsDir() {
			return fromLayout(ref, "")
		}
		if hasEntry(ref, "manifest.json") {
			return tarball.ImageFromPath(ref, nil)
		}
		return fromOCIArchive(ref, cacheDir)
	}
	r, err := name.ParseReference(ref)
	if err != nil {
		return nil, err
	}
	img, err := remote.Image(r, remote.WithPlatform(Platform), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		return nil, err
	}
	if cacheDir != "" {
		// An unwritable cache makes the cached layers come out short
		// rather than fail: use none.
		dir := filepath.Join(cacheDir, "layers")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "nyanvm: not caching image layers: %v\n", err)
		} else {
			img = cache.Image(img, cache.NewFilesystemCache(dir))
		}
	}
	return img, nil
}

// fromLayout picks the image in an OCI layout: the one with digest, or the
// one for Platform (looking into nested indexes), or the only one.
func fromLayout(dir, digest string) (v1.Image, error) {
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		return nil, err
	}
	if digest != "" {
		h, err := v1.NewHash(digest)
		if err != nil {
			return nil, err
		}
		return idx.Image(h)
	}
	return pick(idx)
}

func pick(idx v1.ImageIndex) (v1.Image, error) {
	m, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	var only *v1.Descriptor
	for i, d := range m.Manifests {
		switch {
		case d.MediaType.IsIndex():
			child, err := idx.ImageIndex(d.Digest)
			if err != nil {
				return nil, err
			}
			if img, err := pick(child); err == nil {
				return img, nil
			}
		case d.MediaType.IsImage():
			if d.Platform != nil && d.Platform.Satisfies(Platform) {
				return idx.Image(d.Digest)
			}
			if d.Platform == nil || d.Platform.OS == "unknown" { // attestations say unknown
				if d.Platform == nil {
					only = &m.Manifests[i]
				}
			}
		}
	}
	if only != nil {
		return idx.Image(only.Digest)
	}
	return nil, fmt.Errorf("no %s/%s image", Platform.OS, Platform.Architecture)
}

// fromOCIArchive unpacks an OCI layout archive into the cache, keyed by the
// archive's path and modification time, and opens it.
func fromOCIArchive(path, cacheDir string) (v1.Image, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if cacheDir == "" {
		cacheDir = os.TempDir()
	}
	abs, _ := filepath.Abs(path)
	dir := filepath.Join(cacheDir, "archives", fmt.Sprintf("%x-%d", fnv(abs), st.ModTime().UnixNano()))
	if _, err := os.Stat(filepath.Join(dir, "index.json")); err != nil {
		if err := untar(path, dir); err != nil {
			return nil, err
		}
	}
	return fromLayout(dir, "")
}

func fnv(s string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint64(s[i])) * 1099511628211
	}
	return h
}

func hasEntry(path, entry string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err != nil {
			return false
		}
		if filepath.Clean(h.Name) == entry {
			return true
		}
	}
}

// untar extracts the regular files and directories of an OCI layout
// archive (blobs, index.json, oci-layout) into dir.
func untar(path, dir string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	tmp := dir + ".tmp"
	os.RemoveAll(tmp)
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		p := filepath.Join(tmp, filepath.Clean("/"+h.Name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			out, err := os.Create(p)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			out.Close()
			if err != nil {
				return err
			}
		}
	}
	return os.Rename(tmp, dir)
}

// Config is the image's runtime configuration.
func (i *Image) Config() v1.Config { return i.cfg.Config }

// Rootfs returns the image's filesystem as one tar stream, layers applied
// (whiteouts processed, later layers winning). Close it when done.
func (i *Image) Rootfs() io.ReadCloser { return mutate.Extract(i.img) }

// Digest is the image's manifest digest.
func (i *Image) Digest() string {
	h, err := i.img.Digest()
	if err != nil {
		return ""
	}
	return h.String()
}
