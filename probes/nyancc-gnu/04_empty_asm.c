/* P0-4: empty-template asm = compiler barrier / value hider */
#define barrier() __asm__ __volatile__("" : : : "memory")
#define OPTIMIZER_HIDE_VAR(var) __asm__ ("" : "=r" (var) : "0" (var))
#define RELOC_HIDE(ptr, off) ({ unsigned long __ptr; __asm__ ("" : "=r"(__ptr) : "0"(ptr)); (typeof(ptr)) (__ptr + (off)); })
int g;
int f(int x) { barrier(); OPTIMIZER_HIDE_VAR(x); int *p = RELOC_HIDE(&g, 0); return x + *p; }
