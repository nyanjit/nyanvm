/* P1-9: builtins */
unsigned long os(char *p) { return __builtin_object_size(p, 0) + __builtin_dynamic_object_size(p, 1); }
void pf(const void *p) { __builtin_prefetch(p); __builtin_prefetch(p, 1, 3); }
void *aa(void *p) { return __builtin_assume_aligned(p, 16); }
int ffs(int x) { return __builtin_ffs(x) + __builtin_ffsl(x) + __builtin_ffsll(x); }
void *mc(void *d, const void *s, unsigned long n) { __builtin_memset(d, 0, n); return __builtin_memcpy(d, s, n); }
int cmp(const char *a, const char *b) { return __builtin_strcmp(a, b) + (int)__builtin_strlen(a) + __builtin_memcmp(a, b, 1); }
void *ra(void) { return __builtin_return_address(0); }
void *fa(void) { return __builtin_frame_address(0); }
