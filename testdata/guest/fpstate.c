// fpstate checks that the FP and SIMD state survives syscalls, a signal
// whose handler clobbers it, and fork, and that the FP rounding mode does.
#include <fenv.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

static void set_v(uint64_t seed) {
	uint64_t v[32];
	for (int i = 0; i < 32; i++)
		v[i] = seed * 0x9e3779b97f4a7c15ull + i;
	__asm__ volatile(
		"ldp q16, q17, [%0, #0]\n ldp q18, q19, [%0, #32]\n"
		"ldp q20, q21, [%0, #64]\n ldp q22, q23, [%0, #96]\n"
		"ldp q24, q25, [%0, #128]\n ldp q26, q27, [%0, #160]\n"
		"ldp q28, q29, [%0, #192]\n ldp q30, q31, [%0, #224]\n"
		:: "r"(v) : "memory", "v16", "v17", "v18", "v19", "v20", "v21", "v22", "v23",
		  "v24", "v25", "v26", "v27", "v28", "v29", "v30", "v31");
}

static void get_v(uint64_t v[32]) {
	__asm__ volatile(
		"stp q16, q17, [%0, #0]\n stp q18, q19, [%0, #32]\n"
		"stp q20, q21, [%0, #64]\n stp q22, q23, [%0, #96]\n"
		"stp q24, q25, [%0, #128]\n stp q26, q27, [%0, #160]\n"
		"stp q28, q29, [%0, #192]\n stp q30, q31, [%0, #224]\n"
		:: "r"(v) : "memory");
}

static int check_v(const char *what, uint64_t seed) {
	uint64_t v[32];
	get_v(v);
	for (int i = 0; i < 32; i++)
		if (v[i] != seed * 0x9e3779b97f4a7c15ull + i) {
			printf("%s: v[%d] = %#llx\n", what, i, (unsigned long long)v[i]);
			return 1;
		}
	return 0;
}

static void handler(int sig) {
	(void)sig;
	set_v(99); // clobber; sigreturn must restore the interrupted state
	fesetround(FE_TOWARDZERO);
}

int main(void) {
	int fails = 0;
	signal(SIGUSR1, handler);
	fesetround(FE_UPWARD);
	set_v(1);
	getppid();
	fails += check_v("after syscall", 1);
	set_v(2);
	kill(getpid(), SIGUSR1);
	fails += check_v("after signal", 2);
	if (fegetround() != FE_UPWARD) {
		printf("rounding mode lost\n");
		fails++;
	}
	set_v(3);
	pid_t p = fork();
	if (p == 0)
		_exit(check_v("child", 3) + (fegetround() != FE_UPWARD));
	int st;
	waitpid(p, &st, 0);
	fails += WEXITSTATUS(st) + check_v("parent after fork", 3);
	printf("fpstate: %s\n", fails ? "FAIL" : "ok");
	return fails != 0;
}
