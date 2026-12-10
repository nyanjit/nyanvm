/* P0-3/7: section + used (initcalls); check with -c then readelf -S */
typedef int (*initcall_t)(void);
static int my_init(void) { return 0; }
static initcall_t __initcall_my_init6 __attribute__((__used__, __section__(".initcall6.init"))) = my_init;
