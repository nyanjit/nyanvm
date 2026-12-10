package vm

import (
	"archive/tar"
	"fmt"
	"io"
	"path"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// populateTar applies a tar stream (a container image's flattened layers)
// to root, keeping modes, owners and modification times, hard links and
// symbolic links. Character and block devices are skipped: /dev is mounted
// over them.
func populateTar(ctx context.Context, vfsObj *vfs.VirtualFilesystem, creds *auth.Credentials, root vfs.VirtualDentry, r io.Reader) error {
	pop := func(p string) *vfs.PathOperation {
		return &vfs.PathOperation{Root: root, Start: root, Path: fspathParse(p)}
	}
	// Directories' metadata is set at the end, once their entries are in.
	type dirMeta struct {
		path string
		h    *tar.Header
	}
	var dirs []dirMeta
	mkdirs := func(p string) error {
		var parts []string
		for d := path.Dir(p); d != "/"; d = path.Dir(d) {
			parts = append(parts, d)
		}
		for i := len(parts) - 1; i >= 0; i-- {
			if err := vfsObj.MkdirAt(ctx, creds, pop(parts[i]), &vfs.MkdirOptions{Mode: 0o755}); err != nil && !linuxerr.Equals(linuxerr.EEXIST, err) {
				return err
			}
		}
		return nil
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		p := path.Clean("/" + h.Name)
		if p == "/" {
			if h.Typeflag == tar.TypeDir {
				dirs = append(dirs, dirMeta{p, h})
			}
			continue
		}
		if err := mkdirs(p); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		mode := linux.FileMode(h.Mode & 0o7777)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := vfsObj.MkdirAt(ctx, creds, pop(p), &vfs.MkdirOptions{Mode: mode}); err != nil && !linuxerr.Equals(linuxerr.EEXIST, err) {
				return fmt.Errorf("%s: %w", p, err)
			}
			dirs = append(dirs, dirMeta{p, h})
			continue
		case tar.TypeReg:
			fd, err := vfsObj.OpenAt(ctx, creds, pop(p), &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_WRONLY | linux.O_TRUNC, Mode: mode})
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			_, err = io.Copy(&fdWriter{ctx: ctx, fd: fd}, tr)
			fd.DecRef(ctx)
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
		case tar.TypeSymlink:
			if err := vfsObj.SymlinkAt(ctx, creds, pop(p), h.Linkname); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
		case tar.TypeLink:
			if err := vfsObj.LinkAt(ctx, creds, pop(path.Clean("/"+h.Linkname)), pop(p)); err != nil {
				return fmt.Errorf("%s -> %s: %w", p, h.Linkname, err)
			}
			continue // shares the target's metadata
		case tar.TypeFifo:
			if err := vfsObj.MknodAt(ctx, creds, pop(p), &vfs.MknodOptions{Mode: linux.ModeNamedPipe | mode}); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
		default:
			continue // devices, and anything else
		}
		if err := setMeta(ctx, vfsObj, creds, pop(p), h, h.Typeflag != tar.TypeSymlink); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := setMeta(ctx, vfsObj, creds, pop(dirs[i].path), dirs[i].h, true); err != nil {
			return fmt.Errorf("%s: %w", dirs[i].path, err)
		}
	}
	return nil
}

// setMeta sets the owner, the modification time and (for anything but a
// symbolic link) the mode, setuid and sticky bits included, of the file at
// pop.
func setMeta(ctx context.Context, vfsObj *vfs.VirtualFilesystem, creds *auth.Credentials, pop *vfs.PathOperation, h *tar.Header, withMode bool) error {
	st := linux.Statx{
		Mask:  linux.STATX_UID | linux.STATX_GID | linux.STATX_MTIME,
		UID:   uint32(h.Uid),
		GID:   uint32(h.Gid),
		Mtime: linux.StatxTimestamp{Sec: h.ModTime.Unix(), Nsec: uint32(h.ModTime.Nanosecond())},
	}
	if withMode {
		st.Mask |= linux.STATX_MODE
		st.Mode = uint16(h.Mode & 0o7777)
	}
	return vfsObj.SetStatAt(ctx, creds, pop, &vfs.SetStatOptions{Stat: st})
}
