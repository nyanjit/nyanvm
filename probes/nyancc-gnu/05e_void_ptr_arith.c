/* P0-5: void* and function-pointer arithmetic, sizeof(void) */
void *adv(void *p, int n) { return p + n; }
_Static_assert(sizeof(void) == 1, "sizeof void");
void fn(void);
unsigned long fpa(void) { return (unsigned long)(fn + 1); }
