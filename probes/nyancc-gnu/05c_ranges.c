/* P0-5: case ranges and [a ... b] designators */
static const int tbl[16] = { [0 ... 7] = 1, [8 ... 15] = 2 };
int f(int c) { switch (c) { case 'a' ... 'z': return 1; case 0 ... 9: return 2; } return tbl[c & 15]; }
