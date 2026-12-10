/* P0-2: compiler_attributes.h relies on truthful __has_attribute/__has_builtin */
#if !__has_attribute(__section__) || !__has_attribute(__aligned__) || !__has_attribute(__packed__)
#error "__has_attribute lies or attribute unsupported"
#endif
#if !__has_builtin(__builtin_expect)
#error "__has_builtin"
#endif
int x;
