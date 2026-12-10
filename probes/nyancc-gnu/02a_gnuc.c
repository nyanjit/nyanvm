/* P0-2: opt-in __GNUC__ (compiler-gcc.h needs >= 8.1) */
#if !defined(__GNUC__) || (__GNUC__ * 10000 + __GNUC_MINOR__ * 100 + __GNUC_PATCHLEVEL__) < 80100
#error "__GNUC__ missing or too old"
#endif
int x;
