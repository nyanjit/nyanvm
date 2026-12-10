/* P0-3: aligned on types/members/objects, packed */
struct __attribute__((__packed__)) p { char c; int i; };
_Static_assert(sizeof(struct p) == 5, "packed");
struct a { char c; int i __attribute__((__aligned__(16))); };
_Static_assert(sizeof(struct a) == 32, "member aligned");
typedef struct { long x; } __attribute__((__aligned__(64))) cacheline_t;
_Static_assert(_Alignof(cacheline_t) == 64, "type aligned");
static char buf[10] __attribute__((__aligned__(32)));
char *g(void) { return buf; }
