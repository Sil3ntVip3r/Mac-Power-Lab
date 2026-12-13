#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>

static int created, joined, mode;
static int createFake(pthread_t *tid, const pthread_attr_t *attr,
                      void *(*worker)(void *), void *arg) {
    if (created == mode) return 1;
    *tid = (pthread_t)(long)++created;
    if (mode < -1 && created == 1) raise(-mode);
    return 0;
}
static int joinFake(pthread_t tid, void **result) {
    if ((long)tid != ++joined) abort();
    return 0;
}

#define pthread_create createFake
#define pthread_join joinFake
#define main workload
#include "cpu_stress.c"
#undef main

int main(int argc, char **argv) {
    mode = atoi(argv[3]);
    int status = workload(argc, argv);
    printf("created=%d joined=%d running=%d\n", created, joined, keep_running);
    return status;
}
