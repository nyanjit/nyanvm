/* P0-3: mode */
typedef int s8 __attribute__((__mode__(QI)));
typedef unsigned int u64m __attribute__((__mode__(DI)));
typedef int word_t __attribute__((__mode__(__word__)));
_Static_assert(sizeof(s8) == 1 && sizeof(u64m) == 8 && sizeof(word_t) == sizeof(long), "mode");
