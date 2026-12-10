/* P0-2: __COUNTER__ (__UNIQUE_ID) */
#define CAT2(a,b) a##b
#define CAT(a,b) CAT2(a,b)
#define UNIQUE_ID(p) CAT(p, __COUNTER__)
int UNIQUE_ID(v_);
int UNIQUE_ID(v_);
