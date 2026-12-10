/* P0-6: pointer-sign mismatch must be a warning (kernel: -Wno-pointer-sign).
   Compile with: -std=gnu11 -Wno-pointer-sign -fno-strict-aliasing -fwrapv -fno-common
                 -fno-delete-null-pointer-checks -fno-PIE -Wall -Wundef -Wno-trigraphs */
unsigned long strlen_u(const unsigned char *s);
unsigned long f(const char *s) { return strlen_u(s); }
