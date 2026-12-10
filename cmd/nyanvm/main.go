// Command nyanvm runs an arm64 Linux program on gVisor's Sentry, embedded in
// this process, with guest code executed by nyanvm's binary translator.
//
//	nyanvm -root DIR program [args...]
//
// DIR is copied into the guest's root filesystem (a tmpfs); program is a
// path inside it.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/pprof"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/nyanjit/nyanvm/bt"
	"github.com/nyanjit/nyanvm/image"
	"github.com/nyanjit/nyanvm/vm"
)

func main() {
	root := flag.String("root", "", "host directory copied into the guest's /")
	imageRef := flag.String("image", "", "boot from an OCI image: a registry `reference`, oci:DIR, oci-archive:FILE or docker-archive:FILE")
	cacheDir := flag.String("cache", defaultCacheDir(), "`directory` caching pulled image layers (default $XDG_CACHE_HOME/nyanvm, or ~/.cache/nyanvm)")
	entrypoint := flag.String("entrypoint", "", "override the image's entrypoint (`program`)")
	workdir := flag.String("w", "", "working `directory` (default: the image's, or /)")
	userSpec := flag.String("u", "", "`user`[:group] to run as (default: the image's, or root)")
	cpuprofile := flag.String("cpuprofile", "", "write a CPU profile of nyanvm to `file`")
	memprofile := flag.String("memprofile", "", "write an allocation profile of nyanvm to `file`")
	var extraEnv []string
	flag.Func("e", "add `KEY=VALUE` to the guest environment (repeatable)", func(kv string) error {
		extraEnv = append(extraEnv, kv)
		return nil
	})
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: nyanvm -root DIR program [args...]\n       nyanvm -image REF [program [args...]]\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if os.Getenv("GOGC") == "" {
		// Translation and the Sentry allocate briskly; collecting at twice
		// the live heap instead of at its size made fork about 12% faster
		// for about 6 MB more memory.
		debug.SetGCPercent(200)
	}
	if *root == "" && *imageRef == "" || *imageRef == "" && flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	proc := vm.Process{Root: *root, Argv: flag.Args(), Env: []string{"PATH=/bin:/usr/bin", "HOME=/"}}
	if *imageRef != "" {
		img, err := image.Open(*imageRef, *cacheDir)
		if err != nil {
			fatal(err)
		}
		cfg := img.Config()
		// As docker run: arguments replace the image's Cmd, the
		// entrypoint stays unless overridden (which also drops Cmd).
		ep, cmd := cfg.Entrypoint, cfg.Cmd
		if *entrypoint != "" {
			ep, cmd = []string{*entrypoint}, nil
		}
		if flag.NArg() > 0 {
			cmd = flag.Args()
		}
		proc.Argv = append(append([]string(nil), ep...), cmd...)
		if len(proc.Argv) == 0 {
			fatal(fmt.Errorf("image %s has no entrypoint or command; give a program", *imageRef))
		}
		proc.Env = cfg.Env
		if len(proc.Env) == 0 {
			proc.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
		}
		proc.Cwd, proc.User = cfg.WorkingDir, cfg.User
		rootfs := img.Rootfs()
		defer rootfs.Close()
		proc.RootTar = rootfs
	}
	if _, err := unix.IoctlGetTermios(0, unix.TCGETS); err == nil && os.Getenv("TERM") != "" {
		proc.Env = setEnv(proc.Env, "TERM="+os.Getenv("TERM"))
	}
	for _, kv := range extraEnv {
		proc.Env = setEnv(proc.Env, kv)
	}
	if *workdir != "" {
		proc.Cwd = *workdir
	}
	if *userSpec != "" {
		proc.User = *userSpec
	}
	if *cpuprofile != "" {
		f, err := os.Create(*cpuprofile)
		if err != nil {
			fatal(err)
		}
		pprof.StartCPUProfile(f)
	}
	v, err := vm.Boot()
	if err != nil {
		fatal(err)
	}
	ws, err := v.Run(proc)
	if err != nil {
		fatal(err)
	}
	pprof.StopCPUProfile()
	if err := bt.WriteDeclineLog(); err != nil {
		fmt.Fprintf(os.Stderr, "nyanvm: %v\n", err)
	}
	if *memprofile != "" {
		if f, err := os.Create(*memprofile); err == nil {
			pprof.Lookup("allocs").WriteTo(f, 0)
			f.Close()
		}
	}
	if ws.Signaled() {
		fmt.Fprintf(os.Stderr, "nyanvm: killed by signal %d\n", ws.TerminationSignal())
		os.Exit(128 + int(ws.TerminationSignal()))
	}
	os.Exit(int(ws.ExitStatus()))
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "nyanvm: %v\n", err)
	os.Exit(1)
}

// setEnv sets KEY=VALUE in env, replacing an earlier KEY.
func setEnv(env []string, kv string) []string {
	key, _, _ := strings.Cut(kv, "=")
	for i, e := range env {
		if k, _, _ := strings.Cut(e, "="); k == key {
			out := append([]string(nil), env...)
			out[i] = kv
			return out
		}
	}
	return append(append([]string(nil), env...), kv)
}

// defaultCacheDir is $XDG_CACHE_HOME/nyanvm, or ~/.cache/nyanvm when
// XDG_CACHE_HOME is unset or not absolute (the XDG Base Directory
// specification says to ignore relative paths).
func defaultCacheDir() string {
	base := os.Getenv("XDG_CACHE_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, "nyanvm")
}
