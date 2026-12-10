/* P1-8: computed goto (BPF interpreter ___bpf_prog_run) */
int run(const unsigned char *ops) {
	static const void *const tbl[] = { &&op_add, &&op_ret };
	int acc = 0;
#define NEXT goto *tbl[*ops++]
	NEXT;
op_add: acc++; NEXT;
op_ret: return acc;
}
