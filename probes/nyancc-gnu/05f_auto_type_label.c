/* P0-5: __auto_type, __label__ */
#define max(a,b) ({ __auto_type _a = (a); __auto_type _b = (b); _a > _b ? _a : _b; })
int f(int x, int y) { return max(x, y); }
int g(int x) { ({ __label__ out; if (x) goto out; x = 3; out: ; }); return x; }
