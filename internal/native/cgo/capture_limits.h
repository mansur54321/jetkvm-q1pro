#ifndef JETKVM_CAPTURE_LIMITS_H
#define JETKVM_CAPTURE_LIMITS_H

#include <stdbool.h>
#include <stdint.h>

/* YUYV uses two bytes per pixel; NV12 uses 1.5 bytes per pixel.
 * Rockit requires the allocated height to be a multiple of 16. */
enum {
    Q1_WIDE_WIDTH = 1920, Q1_WIDE_HEIGHT = 1080,
    Q1_TALL_WIDTH = 1600, Q1_TALL_HEIGHT = 1200,
    Q1_MAX_WIDTH = 3840, Q1_MAX_HEIGHT = 2160,
    Q1_CAPTURE_BLOCK_BYTES = Q1_WIDE_WIDTH * ((Q1_WIDE_HEIGHT + 15) & ~15) * 2,
    Q1_NV12_BLOCK_BYTES = (Q1_WIDE_WIDTH * ((Q1_WIDE_HEIGHT + 15) & ~15) * 3) / 2
};

static inline uint64_t q1_nv12_frame_bytes(uint32_t width, uint32_t height)
{
    return ((uint64_t)width * (((uint64_t)height + 15) & ~(uint64_t)15) * 3) / 2;
}

static inline uint64_t q1_yuyv_frame_bytes(uint32_t width, uint32_t height)
{
    return (uint64_t)width * (((uint64_t)height + 15) & ~(uint64_t)15) * 2;
}

static inline bool q1_capture_timing_fits(uint32_t width, uint32_t height)
{
    return width && height &&
        ((width <= Q1_WIDE_WIDTH && height <= Q1_WIDE_HEIGHT) ||
         (width <= Q1_WIDE_HEIGHT && height <= Q1_WIDE_WIDTH) ||
         (width <= Q1_TALL_WIDTH && height <= Q1_TALL_HEIGHT));
}

static inline bool q1_capture_timing_fits_4k(uint32_t width, uint32_t height)
{
    return width && height && width <= Q1_MAX_WIDTH && height <= Q1_MAX_HEIGHT &&
        (uint64_t)width * height <= (uint64_t)Q1_MAX_WIDTH * Q1_MAX_HEIGHT;
}

#endif
