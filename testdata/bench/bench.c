/* CPU-bound guest benchmarks; each reports its own time so VM startup is
 * excluded. Usage: bench [name...] */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

static double now(void) {
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return ts.tv_sec + ts.tv_nsec * 1e-9;
}

__attribute__((noinline)) static long fib(int n) { return n < 2 ? n : fib(n - 1) + fib(n - 2); }

static unsigned char buf[1 << 20];
static char sbuf[1 << 20];
static char dst[1 << 20];
static unsigned char sieve[1 << 22];

static long b_fib(void) { return fib(30); }

static long b_fnv(void) {
	unsigned h = 2166136261u;
	for (int r = 0; r < 16; r++)
		for (int i = 0; i < (int)sizeof buf; i++) h = (h ^ buf[i]) * 16777619u;
	return h;
}

static long b_memcpy(void) {
	long s = 0;
	for (int r = 0; r < 400; r++) {
		memcpy(dst, sbuf, sizeof sbuf);
		s += dst[r * 7];
	}
	return s;
}

static long b_strlen(void) {
	long s = 0;
	for (int r = 0; r < 400; r++) s += strlen(sbuf + r);
	return s;
}

static long b_sieve(void) {
	long n = sizeof sieve, c = 0;
	for (int r = 0; r < 2; r++) {
		memset(sieve, 1, n);
		for (long i = 2; i * i < n; i++)
			if (sieve[i])
				for (long j = i * i; j < n; j += i) sieve[j] = 0;
	}
	for (long i = 2; i < n; i++) c += sieve[i];
	return c;
}

static long b_qsort_cmp_calls;
static int cmp(const void *a, const void *b) {
	b_qsort_cmp_calls++;
	unsigned x = *(const unsigned *)a, y = *(const unsigned *)b;
	return (x > y) - (x < y);
}
static long b_qsort(void) {
	static unsigned v[200000];
	unsigned s = 1;
	for (int i = 0; i < 200000; i++) v[i] = s = s * 1103515245u + 12345u;
	qsort(v, 200000, sizeof v[0], cmp);
	return v[1000];
}

static struct { const char *name; long (*fn)(void); } benches[] = {
	{"fib", b_fib}, {"fnv", b_fnv}, {"memcpy", b_memcpy}, {"strlen", b_strlen}, {"sieve", b_sieve}, {"qsort", b_qsort},
};

/* REPEAT=n runs each benchmark n times and reports the fastest run, which
 * excludes one-time costs such as translation. */
int main(int argc, char **argv) {
	memset(buf, 7, sizeof buf);
	memset(sbuf, 'a', sizeof sbuf - 1);
	const char *rep = getenv("REPEAT");
	int repeat = rep ? atoi(rep) : 1;
	if (repeat < 1) repeat = 1;
	for (size_t i = 0; i < sizeof benches / sizeof benches[0]; i++) {
		int run = argc < 2;
		for (int a = 1; a < argc; a++) run |= !strcmp(argv[a], benches[i].name);
		if (!run) continue;
		double best = 1e9;
		long r = 0;
		for (int k = 0; k < repeat; k++) {
			double t = now();
			r = benches[i].fn();
			t = now() - t;
			if (t < best) best = t;
		}
		printf("%-7s %8.1f ms  (%ld)\n", benches[i].name, best * 1e3, r);
	}
	return 0;
}
