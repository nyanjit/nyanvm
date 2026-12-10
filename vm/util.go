package vm

import (
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

func fspathParse(p string) fspath.Path { return fspath.Parse(p) }

// fdWriter adapts a vfs.FileDescription to io.Writer.
type fdWriter struct {
	ctx context.Context
	fd  *vfs.FileDescription
}

func (w *fdWriter) Write(p []byte) (int, error) {
	n, err := w.fd.Write(w.ctx, usermem.BytesIOSequence(p), vfs.WriteOptions{})
	return int(n), err
}
