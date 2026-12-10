/* P0-1: -std=gnu11; kernel include/linux/types.h & stddef.h define these */
typedef _Bool bool;
enum { false = 0, true = 1 };
int f(bool b) { return b ? true : false; }
