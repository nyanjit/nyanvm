# nolibc

These are the headers of the Linux kernel's `tools/include/nolibc`, taken from LKL 6.18 (github.com/lkl/linux commit 642b93a78e92). They are licensed LGPL-2.1 OR MIT, as each file's SPDX line says. The guest test programs in `testdata/guest` are built against them:

    gcc -O2 -static -nostdlib -ffreestanding -fno-stack-protector \
        -mgeneral-regs-only -mno-outline-atomics \
        -I testdata/nolibc -include nolibc.h prog.c -o prog -lgcc

The Linux UAPI headers they include come from the host (`linux-libc-dev`).
