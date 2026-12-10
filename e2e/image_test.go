package e2e

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/nyanjit/nyanvm/image"
	"github.com/nyanjit/nyanvm/vm"
)

type entry struct {
	name, body, link string
	typ              byte
	mode             int64
	uid              int
}

func layer(t *testing.T, entries []entry) v1.Layer {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Uid: e.uid, Gid: e.uid, Linkname: e.link, ModTime: time.Unix(1700000000, 0)}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, e.body)
	}
	tw.Close()
	data := buf.Bytes()
	l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil })
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestOCIImage boots an image from an OCI layout: two layers (the second
// deleting a file of the first with a whiteout), hard links, and a config
// with an entrypoint, environment, working directory and a named user.
func TestOCIImage(t *testing.T) {
	bb, err := os.ReadFile("/usr/bin/busybox")
	if err != nil {
		t.Skip("no static busybox")
	}
	base := layer(t, []entry{
		{name: "bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "bin/busybox", typ: tar.TypeReg, mode: 0o755, body: string(bb)},
		{name: "bin/sh", typ: tar.TypeLink, link: "bin/busybox"},
		{name: "bin/id", typ: tar.TypeLink, link: "bin/busybox"},
		{name: "bin/cat", typ: tar.TypeLink, link: "bin/busybox"},
		{name: "bin/ls", typ: tar.TypeSymlink, link: "busybox"},
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, body: "root:x:0:0::/root:/bin/sh\napp:x:1000:1000::/home/app:/bin/sh\n"},
		{name: "etc/group", typ: tar.TypeReg, mode: 0o644, body: "root:x:0:\napp:x:1000:\nstaff:x:50:app\n"},
		{name: "etc/gone", typ: tar.TypeReg, mode: 0o644, body: "x\n"},
		{name: "home/app/", typ: tar.TypeDir, mode: 0o750, uid: 1000},
	})
	top := layer(t, []entry{
		{name: "etc/.wh.gone", typ: tar.TypeReg},
		{name: "etc/kept", typ: tar.TypeReg, mode: 0o600, uid: 1000, body: "kept\n"},
	})
	img, err := mutate.AppendLayers(empty.Image, base, top)
	if err != nil {
		t.Fatal(err)
	}
	img, err = mutate.ConfigFile(img, &v1.ConfigFile{OS: "linux", Architecture: "arm64", Config: v1.Config{
		Entrypoint: []string{"sh", "-c"},
		Cmd:        []string{`id; echo FOO=$FOO HOME=$HOME; pwd; cat /etc/kept; cat /etc/gone 2>/dev/null || echo gone; ls -la /bin/sh | (read m n rest; echo links=$n)`},
		Env:        []string{"PATH=/bin", "FOO=bar"},
		WorkingDir: "/home/app",
		User:       "app",
	}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	p, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.AppendImage(img, layout.WithPlatform(image.Platform)); err != nil {
		t.Fatal(err)
	}

	im, err := image.Open("oci:"+dir, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := im.Config()
	rootfs := im.Rootfs()
	defer rootfs.Close()
	v, err := vm.Boot()
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	ws, err := v.Run(vm.Process{
		RootTar: rootfs,
		Argv:    append(cfg.Entrypoint, cfg.Cmd...),
		Env:     cfg.Env,
		Cwd:     cfg.WorkingDir,
		User:    cfg.User,
		Stdio:   [3]*os.File{nil, out, nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out.Name())
	want := "uid=1000(app) gid=1000(app) groups=1000(app),50(staff)\nFOO=bar HOME=/home/app\n/home/app\nkept\ngone\nlinks=4\n"
	if string(got) != want || ws.ExitStatus() != 0 {
		t.Fatalf("got %q status %d, want %q", got, ws.ExitStatus(), want)
	}
}
