/* P0-5: return of a void expression in a void function */
void a(void) {}
void b(void) { return a(); }
