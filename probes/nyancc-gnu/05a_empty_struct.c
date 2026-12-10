/* P0-5: empty structs (UP spinlock_t, lock_class_key) */
typedef struct { } arch_spinlock_t;
struct lock_class_key { };
struct s { int a; arch_spinlock_t l; };
_Static_assert(sizeof(arch_spinlock_t) == 0, "empty struct size 0");
