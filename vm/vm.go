// Package vm runs Linux programs on gVisor's Sentry, embedded in this
// process, with nyanvm's binary-translation platform.
//
// It uses the Sentry as a library: no runsc, no sandbox or gofer
// processes, no namespaces or seccomp traps. The guest root filesystem is a
// tmpfs populated from a host directory.
package vm

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fd"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/sentry/devices/memdev"
	"gvisor.dev/gvisor/pkg/sentry/devices/ttydev"
	"gvisor.dev/gvisor/pkg/sentry/fdimport"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/cgroup2fs"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/dev"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/devpts"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/host"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/proc"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/sys"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/tmpfs"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/user"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/loader"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	_ "gvisor.dev/gvisor/pkg/sentry/syscalls/linux" // registers the Linux syscall table
	sentrytime "gvisor.dev/gvisor/pkg/sentry/time"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/sentry/vfs"

	"github.com/nyanjit/nyanvm/internal/hostterm"
	"github.com/nyanjit/nyanvm/platform/nyanjit"
)

// VM is a booted Sentry.
type VM struct {
	k     *kernel.Kernel
	creds *auth.Credentials
}

// Boot creates a kernel on the nyanjit platform.
func Boot() (*VM, error) {
	log.SetLevel(log.Warning)
	cpuid.Initialize()
	if err := usage.Init(); err != nil {
		return nil, fmt.Errorf("vm: memory accounting: %w", err)
	}
	plat, err := nyanjit.New(platform.Options{})
	if err != nil {
		return nil, fmt.Errorf("vm: platform: %w", err)
	}
	k := &kernel.Kernel{Platform: plat}

	memfd, err := memutil.CreateMemFD("nyanvm-memory", 0)
	if err != nil {
		return nil, fmt.Errorf("vm: memory file: %w", err)
	}
	mf, err := pgalloc.NewMemoryFile(os.NewFile(uintptr(memfd), "nyanvm-memory"), pgalloc.MemoryFileOpts{})
	if err != nil {
		return nil, fmt.Errorf("vm: memory file: %w", err)
	}
	k.SetMemoryFile(mf)

	vdso, err := loader.PrepareVDSO(k.MemoryFile())
	if err != nil {
		return nil, fmt.Errorf("vm: vdso: %w", err)
	}
	tk := kernel.NewTimekeeper()
	params := kernel.NewVDSOParamPage(k.MemoryFile(), vdso.ParamsFileRange())
	tk.SetClocks(sentrytime.NewCalibratedClocks(false), params)

	features, err := guestFeatureSet()
	if err != nil {
		return nil, err
	}
	creds := auth.NewRootCredentials(auth.NewRootUserNamespace())
	netns, err := newNetworkNamespace(tk, creds.UserNamespace, k)
	if err != nil {
		return nil, err
	}
	if err := k.Init(kernel.InitKernelArgs{
		RootNetworkNamespace: netns,
		ApplicationCores:     uint(runtime.GOMAXPROCS(-1)),
		FeatureSet:           features,
		Timekeeper:           tk,
		RootUserNamespace:    creds.UserNamespace,
		Vdso:                 vdso,
		VdsoParams:           params,
		RootUTSNamespace:     kernel.NewUTSNamespace("nyanvm", "nyanvm", creds.UserNamespace),
		RootIPCNamespace:     kernel.NewIPCNamespace(creds.UserNamespace),
		RootPIDNamespace:     kernel.NewRootPIDNamespace(creds.UserNamespace),
		Cgroup2FSInit:        cgroup2fs.NewFilesystem,
	}); err != nil {
		return nil, fmt.Errorf("vm: kernel init: %w", err)
	}
	vfsObj := k.VFS()
	user := &vfs.RegisterFilesystemTypeOptions{AllowUserMount: true, AllowUserList: true}
	vfsObj.MustRegisterFilesystemType(tmpfs.Name, &tmpfs.FilesystemType{}, user)
	vfsObj.MustRegisterFilesystemType(proc.Name, &proc.FilesystemType{}, user)
	vfsObj.MustRegisterFilesystemType(sys.Name, &sys.FilesystemType{}, user)
	vfsObj.MustRegisterFilesystemType(devpts.Name, &devpts.FilesystemType{}, user)
	vfsObj.MustRegisterFilesystemType(dev.Name, &dev.FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{})
	if err := memdev.Register(vfsObj); err != nil {
		return nil, fmt.Errorf("vm: memdev: %w", err)
	}
	if err := ttydev.Register(vfsObj); err != nil {
		return nil, fmt.Errorf("vm: ttydev: %w", err)
	}
	hostFS, err := host.NewFilesystem(k.VFS())
	if err != nil {
		return nil, fmt.Errorf("vm: host filesystem: %w", err)
	}
	k.SetHostMount(k.VFS().NewDisconnectedMount(hostFS, nil, &vfs.MountOptions{Internal: true}))
	return &VM{k: k, creds: creds}, nil
}

// Process describes a program to run.
type Process struct {
	Root string   // host directory copied into the guest's /
	Argv []string // Argv[0] is the guest path of the executable
	Env  []string
	Cwd  string
	// Stdio are the guest's fds 0, 1 and 2; nil entries use this process's.
	Stdio [3]*os.File

	// RootTar, if set, is a tar stream (a container image's flattened
	// layers) applied to the guest's / after Root.
	RootTar io.Reader
	// User is the user the program runs as, in an OCI image's User form
	// (user, uid, user:group, uid:gid); empty is root.
	User string

	// PrepareRoot installs optional services before the guest starts. The
	// returned cleanup runs before the root reference is released.
	PrepareRoot func(context.Context, *vfs.VirtualFilesystem, *auth.Credentials, vfs.VirtualDentry) (cleanup func(), err error)
}

// Run runs a process to completion and returns its wait status.
func (v *VM) Run(p Process) (linux.WaitStatus, error) {
	k := v.k
	ctx := k.SupervisorContext()
	mns, err := k.VFS().NewMountNamespace(ctx, v.creds, "", tmpfs.Name, &vfs.MountOptions{}, k)
	if err != nil {
		return 0, fmt.Errorf("vm: root mount: %w", err)
	}
	root := mns.Root(ctx)
	defer root.DecRef(ctx)
	if p.Root != "" {
		if err := populate(ctx, k.VFS(), v.creds, root, p.Root); err != nil {
			return 0, fmt.Errorf("vm: populate %s: %w", p.Root, err)
		}
	}
	if p.RootTar != nil {
		if err := populateTar(ctx, k.VFS(), v.creds, root, p.RootTar); err != nil {
			return 0, fmt.Errorf("vm: image filesystem: %w", err)
		}
	}
	if p.Root != "" || p.RootTar != nil {
		if err := defaultEtc(ctx, k.VFS(), v.creds, root, "nyanvm"); err != nil {
			return 0, err
		}
	}
	creds, err := guestCredentials(ctx, k.VFS(), root, v.creds, p.User)
	if err != nil {
		return 0, err
	}
	if err := mountStandard(ctx, k.VFS(), v.creds, root); err != nil {
		return 0, err
	}

	if p.PrepareRoot != nil {
		cleanup, err := p.PrepareRoot(ctx, k.VFS(), v.creds, root)
		if err != nil {
			return 0, fmt.Errorf("vm: prepare root: %w", err)
		}
		if cleanup != nil {
			defer cleanup()
		}
	}

	fdTable := k.NewFDTable()
	defer fdTable.DecRef(ctx)
	stdio := map[int]*fd.FD{}
	for i := 0; i < 3; i++ {
		src := i
		if p.Stdio[i] != nil {
			src = int(p.Stdio[i].Fd())
		}
		dup, err := unix.Dup(src)
		if err != nil {
			return 0, err
		}
		stdio[i] = fd.New(dup)
	}
	// A terminal on stdin becomes the guest's console and the controlling
	// terminal of its session, as runsc does for a terminal: otherwise the
	// guest sees no tty (isatty fails), and shells and REPLs do not prompt.
	ttyFile, err := fdimport.Import(ctx, fdTable, stdio, fdimport.ImportOptions{Console: hostterm.IsTerminal(stdio[0].FD())})
	if err != nil {
		return 0, fmt.Errorf("vm: stdio: %w", err)
	}

	ls, err := limits.NewLinuxLimitSet()
	if err != nil {
		return 0, err
	}
	cwd := p.Cwd
	if cwd == "" {
		cwd = "/"
	}
	mns.IncRef()
	env, err := user.MaybeAddExecUserHome(ctx, mns, creds.RealKUID, p.Env)
	if err != nil {
		return 0, fmt.Errorf("vm: home: %w", err)
	}
	args := kernel.CreateProcessArgs{
		Filename:             p.Argv[0],
		Argv:                 p.Argv,
		Envv:                 env,
		WorkingDirectory:     cwd,
		TTY:                  consoleTTY(ttyFile),
		Credentials:          creds,
		FDTable:              fdTable,
		Umask:                0022,
		Limits:               ls,
		MaxSymlinkTraversals: linux.MaxSymlinkTraversals,
		UTSNamespace:         k.RootUTSNamespace(),
		IPCNamespace:         k.RootIPCNamespace(),
		PIDNamespace:         k.RootPIDNamespace(),
		MountNamespace:       mns,
	}
	// Names without a slash are looked up in the guest's PATH.
	if args.Filename, err = user.ResolveExecutablePath(ctx, &args); err != nil {
		return 0, fmt.Errorf("vm: %w", err)
	}
	tg, _, err := k.CreateProcess(args)
	if err != nil {
		return 0, fmt.Errorf("vm: create process: %w", err)
	}
	if err := k.Start(); err != nil {
		return 0, fmt.Errorf("vm: start: %w", err)
	}
	tg.WaitExited()
	return tg.ExitStatus(), nil
}

// mountStandard mounts /proc, /sys, /dev and /dev/pts, creating their mount
// points when the root lacks them.
func mountStandard(ctx context.Context, vfsObj *vfs.VirtualFilesystem, creds *auth.Credentials, root vfs.VirtualDentry) error {
	for _, m := range []struct{ path, fsType string }{
		{"/proc", proc.Name},
		{"/sys", sys.Name},
		{"/dev", dev.Name},
		{"/dev/pts", devpts.Name},
	} {
		pop := &vfs.PathOperation{Root: root, Start: root, Path: fspathParse(m.path)}
		if err := vfsObj.MkdirAt(ctx, creds, pop, &vfs.MkdirOptions{Mode: 0755}); err != nil && !linuxerr.Equals(linuxerr.EEXIST, err) {
			return fmt.Errorf("vm: mkdir %s: %w", m.path, err)
		}
		if _, err := vfsObj.MountAt(ctx, creds, "none", pop, m.fsType, &vfs.MountOptions{GetFilesystemOptions: vfs.GetFilesystemOptions{InternalMount: true}}); err != nil {
			return fmt.Errorf("vm: mount %s: %w", m.path, err)
		}
	}
	return nil
}

// populate copies a host directory tree into the guest filesystem at root.
func populate(ctx context.Context, vfsObj *vfs.VirtualFilesystem, creds *auth.Credentials, root vfs.VirtualDentry, hostRoot string) error {
	return filepath.Walk(hostRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(hostRoot, path)
		if err != nil || rel == "." {
			return err
		}
		pop := &vfs.PathOperation{Root: root, Start: root, Path: fspathParse("/" + rel)}
		mode := linux.FileMode(info.Mode().Perm())
		switch {
		case info.IsDir():
			return vfsObj.MkdirAt(ctx, creds, pop, &vfs.MkdirOptions{Mode: mode})
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return vfsObj.SymlinkAt(ctx, creds, pop, target)
		case info.Mode().IsRegular():
			src, err := os.Open(path)
			if err != nil {
				return err
			}
			defer src.Close()
			fd, err := vfsObj.OpenAt(ctx, creds, pop, &vfs.OpenOptions{
				Flags: linux.O_CREAT | linux.O_WRONLY | linux.O_EXCL,
				Mode:  mode,
			})
			if err != nil {
				return err
			}
			defer fd.DecRef(ctx)
			_, err = io.Copy(&fdWriter{ctx: ctx, fd: fd}, src)
			return err
		}
		return nil // devices, sockets and fifos are skipped
	})
}

// defaultEtc fills /etc/hosts and /etc/hostname when the image leaves them
// empty or out, as container runtimes do (docker export leaves them empty:
// Docker bind-mounts its own). Without a hosts file, resolving "localhost"
// fails.
func defaultEtc(ctx context.Context, vfsObj *vfs.VirtualFilesystem, creds *auth.Credentials, root vfs.VirtualDentry, hostname string) error {
	files := []struct{ path, content string }{
		{"/etc/hosts", "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n127.0.1.1\t" + hostname + "\n"},
		{"/etc/hostname", hostname + "\n"},
	}
	etc := &vfs.PathOperation{Root: root, Start: root, Path: fspathParse("/etc")}
	if st, err := vfsObj.StatAt(ctx, creds, etc, &vfs.StatOptions{}); err != nil || linux.FileMode(st.Mode).FileType() != linux.ModeDirectory {
		return nil // no /etc: leave the image alone
	}
	for _, f := range files {
		pop := &vfs.PathOperation{Root: root, Start: root, Path: fspathParse(f.path)}
		if st, err := vfsObj.StatAt(ctx, creds, pop, &vfs.StatOptions{}); err == nil && st.Size != 0 {
			continue
		}
		fd, err := vfsObj.OpenAt(ctx, creds, pop, &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_WRONLY | linux.O_TRUNC, Mode: 0o644})
		if err != nil {
			return fmt.Errorf("vm: %s: %w", f.path, err)
		}
		_, err = io.WriteString(&fdWriter{ctx: ctx, fd: fd}, f.content)
		fd.DecRef(ctx)
		if err != nil {
			return fmt.Errorf("vm: %s: %w", f.path, err)
		}
	}
	return nil
}

func consoleTTY(f *host.TTYFileDescription) *kernel.TTY {
	if f == nil {
		return nil
	}
	return f.TTY()
}
