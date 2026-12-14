#import <Metal/Metal.h>
#include <signal.h>

// One inert object supplies the device, pipeline, queue and encoder.
// Each command has its own submission index. No Metal device is opened.
static int mode, submitted, waited;
@interface Fake : NSObject
@property int index;
@end
@implementation Fake
- (NSString *)name { return @"fake"; }
- (id)newLibraryWithSource:(NSString *)source options:(id)options error:(NSError **)error { return self; }
- (id)newFunctionWithName:(NSString *)name { return self; }
- (id)newComputePipelineStateWithFunction:(id)fn error:(NSError **)error { return self; }
- (id)newCommandQueue { return self; }
- (id)newBufferWithLength:(NSUInteger)n options:(MTLResourceOptions)opts { return self; }
- (NSUInteger)maxTotalThreadsPerThreadgroup { return 1; }
- (id)commandBuffer { return [Fake new]; }
- (id)computeCommandEncoder { return self; }
- (void)setComputePipelineState:(id)state {}
- (void)setBuffer:(id)b offset:(NSUInteger)o atIndex:(NSUInteger)i {}
- (void)dispatchThreads:(MTLSize)grid threadsPerThreadgroup:(MTLSize)group {}
- (void)endEncoding {}
- (void)commit { self.index = ++submitted; }
- (void)waitUntilCompleted {
    if (++waited != self.index) abort();
    if (mode < -1) raise(-mode);
}
- (NSError *)error {
    if (self.index != mode) return nil;
    return [NSError errorWithDomain:@"fake" code:1 userInfo:@{NSLocalizedDescriptionKey:@"injected"}];
}
- (MTLCommandBufferStatus)status {
    return self.error ? MTLCommandBufferStatusError : MTLCommandBufferStatusCompleted;
}
@end

@interface Clock : NSObject
@end
@implementation Clock
+ (id)dateWithTimeIntervalSinceNow:(double)seconds { return [Clock new]; }
+ (id)date { return [Clock new]; }
- (NSComparisonResult)compare:(id)other { return submitted ? NSOrderedDescending : NSOrderedAscending; }
@end

#define NSDate Clock
#define MTLCreateSystemDefaultDevice() ((id<MTLDevice>)[Fake new])
#define main workload
#include "gpu_stress.m"
#undef main

int main(int argc, char **argv) {
    mode = atoi(argv[3]);
    int status = workload(argc, argv);
    printf("submitted=%d waited=%d running=%d\n", submitted, waited, keepRunning);
    return status;
}
