#include <stdint.h>
#include <stdlib.h>
#include <stdio.h>
#include <sys/sysctl.h>

static int fakeMemory(const char *name, void *out, size_t *len, void *in, size_t n) {
    *(uint64_t *)out = 8ULL << 30;
    return 0;
}

// Stop at the allocation boundary, even for the largest valid argument.
static int fakeAllocate(void **out, size_t alignment, size_t bytes) {
    printf("allocation=%zu\n", bytes);
    exit(0);
}

#define sysctlbyname fakeMemory
#define posix_memalign fakeAllocate
#include "memory_stress.c"
