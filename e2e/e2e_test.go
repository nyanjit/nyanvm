// Package e2e runs guest programs natively and on nyanvm and compares their
// output and exit status.
package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/nyanjit/nyanvm/vm"
)

// build compiles a test program against the vendored nolibc.
func build(t *testing.T, src, opt, out string) {
	t.Helper()
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc not found")
	}
	cmd := exec.Command("gcc", opt, "-static", "-nostdlib", "-ffreestanding", "-fno-stack-protector",
		"-mgeneral-regs-only", "-mno-outline-atomics", "-I", "../testdata/nolibc", "-include", "nolibc.h",
		src, "-o", out, "-lgcc")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gcc: %v\n%s", err, b)
	}
}

func native(t *testing.T, bin string, args ...string) ([]byte, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	out, err := cmd.Output()
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			t.Fatal(err)
		}
	}
	return out, cmd.ProcessState.ExitCode()
}

// guest runs root/name on a fresh VM with argv[0] = "/"+name.
func guest(t *testing.T, root, name string, args ...string) ([]byte, int) {
	t.Helper()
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
		Root:  root,
		Argv:  append([]string{"/" + name}, args...),
		Stdio: [3]*os.File{nil, out, nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	status := int(ws.ExitStatus())
	if ws.Signaled() {
		status = 128 + int(ws.TerminationSignal())
	}
	return b, status
}

func TestHello(t *testing.T) {
	root := t.TempDir()
	build(t, "../testdata/guest/hello.c", "-O2", filepath.Join(root, "hello"))
	got, gs := guest(t, root, "hello", "a", "b")
	want := "hello from nyanvm, argc=3 argv[0]=/hello\n"
	if string(got) != want || gs != 7 {
		t.Fatalf("got %q status %d, want %q status 7", got, gs, want)
	}
}

// TestALU compares the integer, FP and atomic coverage program with a
// native run at several optimization levels.
func TestALU(t *testing.T) {
	for _, opt := range []string{"-O0", "-O1", "-O2", "-O3", "-Os"} {
		t.Run(opt, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "alu")
			build(t, "../testdata/guest/alu.c", opt, bin)
			want, ws := native(t, bin)
			got, gs := guest(t, root, "alu")
			if !bytes.Equal(want, got) || ws != gs {
				t.Fatalf("status %d, want %d; output:\n%s\nwant:\n%s", gs, ws, got, want)
			}
		})
	}
}

// TestGlibcStatic runs a static glibc program: IFUNC selection from
// AT_HWCAP, TLS, SIMD string routines and printf with floating point.
func TestGlibcStatic(t *testing.T) {
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc not found")
	}
	root := t.TempDir()
	src := filepath.Join(t.TempDir(), "g.c")
	os.WriteFile(src, []byte(`#include <stdio.h>
#include <string.h>
#include <stdlib.h>
int main(int c, char **v) {
	char buf[256];
	snprintf(buf, sizeof buf, "%s:%d:%.3f:%e", v[0], c, c * 1.5, 1e-7 / c);
	char *dup = strdup(buf);
	printf("%s %zu %d\n", dup, strlen(dup), strcmp(dup, buf));
	free(dup);
	return 3;
}
`), 0o644)
	bin := filepath.Join(root, "g")
	if b, err := exec.Command("gcc", "-O2", "-static", src, "-o", bin).CombinedOutput(); err != nil {
		t.Fatalf("gcc: %v\n%s", err, b)
	}
	got, gs := guest(t, root, "g", "x")
	want := "/g:2:3.000:5.000000e-08 23 0\n"
	if string(got) != want || gs != 3 {
		t.Fatalf("got %q status %d, want %q status 3", got, gs, want)
	}
}

// TestForkMemory checks fork's memory semantics (testdata/guest/forkmem.c):
// what the child sees at fork, private writes on both sides, shared memory
// and a nested fork, which the platform's fork prefill must not change.
func TestForkMemory(t *testing.T) {
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc not found")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "forkmem")
	if b, err := exec.Command("gcc", "-O2", "-static", "../testdata/guest/forkmem.c", "-o", bin).CombinedOutput(); err != nil {
		t.Fatalf("gcc: %v\n%s", err, b)
	}
	got, gs := guest(t, root, "forkmem")
	if string(got) != "forkmem: ok\n" || gs != 0 {
		t.Fatalf("got %q status %d", got, gs)
	}
}

// TestFPState checks that the FP and SIMD state survives syscalls, a
// signal handler that clobbers it, and fork (testdata/guest/fpstate.c): the
// platform moves it between the CPU and the Sentry lazily.
func TestFPState(t *testing.T) {
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc not found")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "fpstate")
	if b, err := exec.Command("gcc", "-O2", "-static", "../testdata/guest/fpstate.c", "-o", bin, "-lm").CombinedOutput(); err != nil {
		t.Fatalf("gcc: %v\n%s", err, b)
	}
	got, gs := guest(t, root, "fpstate")
	if string(got) != "fpstate: ok\n" || gs != 0 {
		t.Fatalf("got %q status %d", got, gs)
	}
}

// TestInterrupt checks that signals reach threads spinning in translated
// code (testdata/guest/interrupt.c).
func TestInterrupt(t *testing.T) {
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc not found")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "interrupt")
	if b, err := exec.Command("gcc", "-O2", "-static", "../testdata/guest/interrupt.c", "-o", bin).CombinedOutput(); err != nil {
		t.Fatalf("gcc: %v\n%s", err, b)
	}
	got, gs := guest(t, root, "interrupt")
	if string(got) != "interrupt: ok\n" || gs != 0 {
		t.Fatalf("got %q status %d", got, gs)
	}
}

// TestBusyboxShell runs a shell script with pipes, fork/exec, subshells and
// /proc through the host's static busybox.
func TestBusyboxShell(t *testing.T) {
	const busybox = "/usr/bin/busybox"
	data, err := os.ReadFile(busybox)
	if err != nil {
		t.Skip("no static busybox")
	}
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "bin"), 0o755)
	if err := os.WriteFile(filepath.Join(root, "bin", "busybox"), data, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"sh", "seq", "sort", "tr", "wc", "ls", "head", "cat"} {
		os.Symlink("busybox", filepath.Join(root, "bin", a))
	}
	got, gs := guest(t, root, "bin/sh", "-c", `seq 1 5 | sort -r | tr "\n" " "; echo
x=0; for i in $(seq 1 10); do x=$((x+i)); done; echo sum=$x
(exit 3); echo sub=$?
head -1 /proc/self/status
ls /bin | wc -l`)
	want := "5 4 3 2 1 \nsum=55\nsub=3\nName:\thead\n9\n"
	if string(got) != want || gs != 0 {
		t.Fatalf("got %q status %d, want %q", got, gs, want)
	}
}
