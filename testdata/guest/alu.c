/* Integer instruction coverage: every section prints a checksum so a
 * mismatch points at its section. Inputs come from an LCG seeded by argc so
 * the compiler cannot fold them. */
typedef unsigned long u64;
typedef long i64;
typedef unsigned int u32;
typedef int i32;

static u64 seed;
static u64 rnd(void)
{
	seed = seed * 6364136223846793005UL + 1442695040888963407UL;
	return seed ^ (seed >> 29);
}

static u64 mix(u64 h, u64 v) { return (h ^ v) * 0x100000001b3UL + (h >> 7); }

#define SECTION(name, body) do { u64 h = 0; for (int it = 0; it < 2000; it++) { u64 a = rnd(), b = rnd(); int s = (int)(rnd() & 127); (void)s; body } printf("%-10s %016lx\n", name, h); } while (0)


__attribute__((noinline)) static i64 sdiv(i64 a, i64 b) { return b ? a / b : 0; }
__attribute__((noinline)) static u64 udiv(u64 a, u64 b) { return b ? a / b : 0; }
__attribute__((noinline)) static i32 sdiv32(i32 a, i32 b) { return b && !(a == (-2147483647 - 1) && b == -1) ? a / b : 0; }
__attribute__((noinline)) static u32 urem32(u32 a, u32 b) { return b ? a % b : 0; }

static int classify(u64 v)
{
	switch (v % 13) {
	case 0: return 11;
	case 1: return 23;
	case 2: return 5;
	case 3: return 99;
	case 4: return 3;
	case 5: return 71;
	case 6: return 8;
	case 7: return 42;
	case 8: return 17;
	case 9: return 64;
	case 10: return 1;
	default: return -1;
	}
}

struct big { u64 a, b, c, d; u32 e; unsigned short f; unsigned char g; signed char h; };

__attribute__((noinline)) static struct big mkbig(u64 x)
{
	struct big r = { x, x * 3, x ^ 0x5555, ~x, (u32)(x >> 3), (unsigned short)(x >> 17), (unsigned char)x, (signed char)(x >> 9) };
	return r;
}

static i64 fib(int n) { return n < 2 ? n : fib(n - 1) + fib(n - 2); }

static u64 (*ops[4])(u64, u64);
static u64 op_add(u64 a, u64 b) { return a + b; }
static u64 op_xor(u64 a, u64 b) { return a ^ b; }
static u64 op_mul(u64 a, u64 b) { return a * b; }
static u64 op_sub(u64 a, u64 b) { return a - b; }

int main(int argc, char **argv)
{
	seed = 0x1234567 + argc;
	SECTION("add", h = mix(h, a + b); h = mix(h, (u32)a + (u32)b); h = mix(h, a - b); h = mix(h, (u32)a - (u32)b););
	SECTION("logic", h = mix(h, a & b); h = mix(h, a | ~b); h = mix(h, a ^ (b << 3)); h = mix(h, (u32)a & ~(u32)b););
	SECTION("shift", h = mix(h, a << (s & 63)); h = mix(h, a >> (s & 63)); h = mix(h, (u64)((i64)a >> (s & 63))); h = mix(h, (u32)a << (s & 31)); h = mix(h, (u32)((i32)a >> (s & 31))););
	SECTION("rotate", h = mix(h, (a >> (s & 63)) | (a << ((64 - (s & 63)) & 63))); h = mix(h, ((u32)a >> 7) | ((u32)a << 25)););
	SECTION("mul", h = mix(h, a * b); h = mix(h, (u32)a * (u32)b); h = mix(h, (u64)(((unsigned __int128)a * b) >> 64)); h = mix(h, (u64)(((__int128)(i64)a * (i64)b) >> 64)); h = mix(h, (u64)(i64)(i32)a * (i64)(i32)b););
	SECTION("div", h = mix(h, udiv(a, b >> (s & 63))); h = mix(h, (u64)sdiv((i64)a, (i64)b >> (s & 63))); h = mix(h, (u64)sdiv32((i32)a, (i32)b >> (s & 31))); h = mix(h, urem32((u32)a, (u32)b >> (s & 31))););
	SECTION("compare", h = mix(h, (i64)a < (i64)b); h = mix(h, a < b); h = mix(h, (i32)a <= (i32)b); h = mix(h, (u32)a > (u32)b); h = mix(h, a == b || (a & 0xff) == (b & 0xff)); h = mix(h, (i64)a > 0 ? a : b););
	SECTION("select", h = mix(h, a > b ? a + 1 : b); h = mix(h, (i64)a < 0 ? -a : a); h = mix(h, (u32)a > 77 ? ~b : b););
	SECTION("bitops", h = mix(h, a ? __builtin_clzl(a) : 64); h = mix(h, a ? __builtin_ctzl(a) : 64); h = mix(h, __builtin_popcountl(a)); h = mix(h, __builtin_bswap64(a)); h = mix(h, __builtin_bswap32((u32)a)); h = mix(h, __builtin_bswap16((unsigned short)a)); h = mix(h, (u32)a ? __builtin_clz((u32)a) : 32); h = mix(h, __builtin_clrsbl((i64)a)););
	SECTION("bitfield", h = mix(h, (a >> 13) & 0x7ff); h = mix(h, (u64)((i64)(a << 20) >> 41)); h = mix(h, (a & ~(0xffUL << 8)) | ((b & 0xff) << 8)); h = mix(h, (u64)(i64)(signed char)a); h = mix(h, (u64)(i64)(short)a); h = mix(h, (u64)(i64)(i32)a); h = mix(h, (unsigned short)b););
	SECTION("carry", unsigned __int128 x = ((unsigned __int128)a << 64 | b) + ((unsigned __int128)b << 64 | a); h = mix(h, (u64)x); h = mix(h, (u64)(x >> 64)); unsigned __int128 y = ((unsigned __int128)a << 64 | b) - ((unsigned __int128)b << 64 | a); h = mix(h, (u64)y ^ (u64)(y >> 64)););
	SECTION("switch", h = mix(h, (u64)classify(a)););
	{
		ops[0] = op_add; ops[1] = op_xor; ops[2] = op_mul; ops[3] = op_sub;
		SECTION("indirect", h = mix(h, ops[a & 3](a, b)););
	}
	SECTION("struct", struct big x = mkbig(a); h = mix(h, x.a + x.b + x.c + x.d + x.e + x.f + x.g + (u64)(i64)x.h););
	{
		static unsigned char buf[4096];
		SECTION("memory", unsigned off = (unsigned)(a & 4000); *(u64 *)(buf + off) = b; *(u32 *)(buf + ((off + 13) & 4095 & ~3)) = (u32)a; buf[(off + 7) & 4095] = (unsigned char)s; h = mix(h, *(u64 *)(buf + off)); h = mix(h, *(unsigned short *)(buf + (off & ~1))); h = mix(h, (u64)(i64)*(signed char *)(buf + ((off + 3) & 4095))););
	}
	{
		u64 shared = 0;
		SECTION("atomic", h = mix(h, __atomic_fetch_add(&shared, a & 0xff, __ATOMIC_SEQ_CST)); h = mix(h, __atomic_exchange_n(&shared, b, __ATOMIC_ACQ_REL)); u64 e = b; h = mix(h, __atomic_compare_exchange_n(&shared, &e, a, 0, __ATOMIC_SEQ_CST, __ATOMIC_SEQ_CST)); h = mix(h, __atomic_load_n(&shared, __ATOMIC_ACQUIRE)););
	}
	printf("fib        %ld\n", fib(24));
	return (int)(seed & 0x3f);
}
