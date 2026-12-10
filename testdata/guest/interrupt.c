// interrupt checks that signals reach a thread spinning in translated code:
// a SIGALRM ends a busy loop, and a parent kills a child that never makes a
// system call.
#include <signal.h>
#include <stdio.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

static volatile sig_atomic_t fired;
static void on_alarm(int sig) { (void)sig; fired = 1; }

int main(void) {
	signal(SIGALRM, on_alarm);
	alarm(1);
	unsigned long spins = 0;
	while (!fired)
		spins++;
	pid_t p = fork();
	if (p == 0)
		for (volatile unsigned long i = 0;; i++)
			;
	struct timespec ts = {0, 50 * 1000 * 1000};
	nanosleep(&ts, 0);
	kill(p, SIGKILL);
	int st;
	waitpid(p, &st, 0);
	int ok = spins > 0 && WIFSIGNALED(st) && WTERMSIG(st) == SIGKILL;
	printf("interrupt: %s\n", ok ? "ok" : "FAIL");
	return !ok;
}
