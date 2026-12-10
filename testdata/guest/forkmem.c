// forkmem checks fork's memory semantics: the child sees the parent's
// memory as it was at fork, writes on either side stay private (data, bss,
// heap, stack, a private mapping), and MAP_SHARED memory stays shared.
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/wait.h>
#include <unistd.h>

static int data = 1;
static int bss;

static int check(const char *what, int got, int want) {
	if (got != want) {
		printf("%s: got %d, want %d\n", what, got, want);
		return 1;
	}
	return 0;
}

int main(void) {
	volatile int stack = 2;
	int *heap = malloc(sizeof *heap);
	*heap = 3;
	bss = 4;
	int *priv = mmap(0, 4096, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
	int *shared = mmap(0, 4096, PROT_READ | PROT_WRITE, MAP_SHARED | MAP_ANONYMOUS, -1, 0);
	*priv = 5;
	*shared = 6;
	int fails = 0;
	for (int round = 0; round < 3; round++) {
		pid_t p = fork();
		if (p == 0) {
			int f = check("child data", data, 1 + round) + check("child stack", stack, 2 + round) +
				check("child heap", *heap, 3 + round) + check("child bss", bss, 4 + round) +
				check("child priv", *priv, 5 + round) + check("child shared", *shared, 6 + 2 * round);
			data = stack = *heap = bss = *priv = 100;
			*shared += 1;
			// A nested fork sees the child's writes.
			pid_t q = fork();
			if (q == 0)
				_exit(check("grandchild data", data, 100) + check("grandchild priv", *priv, 100));
			int st;
			waitpid(q, &st, 0);
			_exit(f + WEXITSTATUS(st));
		}
		data++, stack++, (*heap)++, bss++, (*priv)++;
		int st;
		waitpid(p, &st, 0);
		fails += WEXITSTATUS(st);
		fails += check("parent data", data, 2 + round) + check("parent stack", stack, 3 + round) +
			check("parent heap", *heap, 4 + round) + check("parent bss", bss, 5 + round) +
			check("parent priv", *priv, 6 + round) + check("parent shared", *shared, 7 + 2 * round);
		*shared += 1;
	}
	printf("forkmem: %s\n", fails ? "FAIL" : "ok");
	return fails != 0;
}
