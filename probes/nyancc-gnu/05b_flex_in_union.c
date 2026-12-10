/* P0-5: flexible arrays in unions (DECLARE_FLEX_ARRAY) */
struct m { int n; union { int a[]; char b[]; }; };
