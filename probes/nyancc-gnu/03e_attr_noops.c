/* P0-3: accept as no-ops; unknown attrs should warn */
__attribute__((__visibility__("hidden"))) int h(void) { return 0; }
__attribute__((__cold__)) void c(void) {}
__attribute__((__format__(printf, 1, 2))) int pf(const char *f, ...);
struct __attribute__((__designated_init__)) di { int a; };
struct ns { char s[4] __attribute__((__nonstring__)); };
__attribute__((__no_instrument_function__)) void ni(void) {}
__attribute__((__no_sanitize_address__)) void nsa(void) {}
__attribute__((__externally_visible__)) void ev(void) {}
__attribute__((__some_unknown_attribute__)) void unk(void) {}
int ft(int x) { switch (x) { case 1: x++; __attribute__((__fallthrough__)); case 2: return x; } return 0; }
