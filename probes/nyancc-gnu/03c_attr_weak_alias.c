/* P0-3/7: weak, alias */
int __attribute__((__weak__)) arch_hook(void) { return 0; }
int real_fn(void) { return 1; }
int alias_fn(void) __attribute__((__alias__("real_fn")));
