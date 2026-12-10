// sysbench measures the kernel paths unkernel publishes numbers for
// (github.com/pithings/unkernel, Benchmarks): getppid, a 64-byte read from
// /dev/zero, a pipe write + read, and fork + exit + wait. Each prints the
// best of five rounds, in ns per operation; arguments select benchmarks.
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <sys/syscall.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

static double now(void) {
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return ts.tv_sec * 1e9 + ts.tv_nsec;
}

static int zero, pfd[2];
static char buf[64];

static void op_getppid(void) { syscall(SYS_getppid); }
static void op_read(void) { (void)!read(zero, buf, 64); }
static void op_pipe(void) {
	(void)!write(pfd[1], buf, 64);
	(void)!read(pfd[0], buf, 64);
}
static void op_fork(void) {
	pid_t p = fork();
	if (p == 0)
		_exit(0);
	waitpid(p, NULL, 0);
}

static int argc_;
static char **argv_;

static void run(const char *name, void (*op)(void), int n) {
	int want = argc_ < 2;
	for (int a = 1; a < argc_; a++)
		want |= !strcmp(argv_[a], name);
	if (!want)
		return;
	double best = 1e30;
	for (int r = 0; r < 5; r++) {
		double t = now();
		for (int i = 0; i < n; i++)
			op();
		t = (now() - t) / n;
		if (t < best)
			best = t;
	}
	printf("%-8s %10.0f ns\n", name, best);
}

int main(int argc, char **argv) {
	argc_ = argc;
	argv_ = argv;
	zero = open("/dev/zero", O_RDONLY);
	if (zero < 0 || pipe(pfd) < 0)
		return 1;
	run("getppid", op_getppid, 100000);
	run("read64", op_read, 100000);
	run("pipe", op_pipe, 50000);
	run("fork", op_fork, 500);
	return 0;
}
