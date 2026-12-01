#include <assert.h>
#include <errno.h>
#include <linux/videodev2.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/select.h>
#include <unistd.h>
#include <rk_debug.h>
#include <rk_mpi_mb.h>
#include <rk_mpi_mmz.h>
#include <rk_mpi_sys.h>
#include <rk_mpi_venc.h>
#include "ctrl.h"
#include "video.h"

extern uint32_t detected_width, detected_height, detected_fps;
extern bool detected_signal, streaming_flag, streaming_stopped, should_exit;
extern int sub_dev_fd;
extern void *run_video_stream(void *arg);
extern void *run_detect_format(void *arg);
extern int video_init(float factor);

static bool pool_available, system_ready, control_open;
static bool driver_supports_nv12;
static uint32_t expected_pool_bytes;
static uint32_t expected_buf_count;
static uint32_t width = 1280, height = 720;
static int active_pool_id;
static struct {
    int reports;
    bool ready;
    char error[32];
    uint16_t w, h;
    uint32_t ctrl_g_dv_w, ctrl_g_dv_h;
} format_probe;
enum { CONTROL_FD = 18 };

RK_S32 RK_MPI_SYS_Init(void) { assert(!system_ready); system_ready = true; return RK_SUCCESS; }
RK_S32 RK_MPI_SYS_Exit(void) { assert(system_ready); system_ready = false; return RK_SUCCESS; }
MB_POOL RK_MPI_MB_CreatePool(MB_POOL_CONFIG_S *cfg)
{
    assert(system_ready && cfg->u64MBSize == expected_pool_bytes && cfg->u32MBCnt == expected_buf_count);
    assert(cfg->enAllocType == MB_ALLOC_TYPE_DMA && cfg->bPreAlloc == RK_TRUE);
    if (!pool_available)
        return MB_INVALID_POOLID;
    active_pool_id++;
    return active_pool_id;
}
RK_S32 RK_MPI_MB_DestroyPool(MB_POOL pool) { assert(pool == active_pool_id && active_pool_id > 0); return RK_SUCCESS; }
void video_report_format(bool ready, const char *error, uint16_t w, uint16_t h, double fps)
{
    (void)fps;
    format_probe.reports++;
    format_probe.ready = ready;
    format_probe.w = w;
    format_probe.h = h;
    if (error) {
        strncpy(format_probe.error, error, sizeof(format_probe.error) - 1);
        format_probe.error[sizeof(format_probe.error) - 1] = '\0';
    } else {
        format_probe.error[0] = '\0';
    }
}

enum scenario {
    BUSY_CHANNEL, RECEIVE_ERROR, THREAD_ERROR, PARTIAL_DMA, POOL_FAIL,
    OVERSIZED_DMA, SUCCESS, ASYNC_ENCODER, BAD_CAPTURE, STALE_DRAIN, DROPPED_PTS
};
static enum scenario scenario;
enum { MAX_DMA = 4, CAPTURE_FD = 17 };
static int blocks[MAX_DMA];
static pthread_mutex_t async_lock = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t async_cond = PTHREAD_COND_INITIALIZER;
static bool allow_encode, encoded, delivered, captured, cache_flushed, cache_flush_ended, idr_requested, rc_configured, superframe_configured, framelost_configured, h264_trans_4x4, ref_buf_shared, live_bitrate_updated;
static int busy_recycled;
static RK_U32 mock_pack_offset = 386060;
static int cache_start_calls, cache_end_calls;
static RK_U32 cache_start_off[2], cache_start_len[2];
static RK_U32 cache_end_off[2], cache_end_len[2];
static RK_U32 last_live_bitrate;
static VENC_CHN_ATTR_S active_venc_attr;
static int dq_count, warmup_requeued, dropped_sent_count, dropped_requeued_mask;
static RK_U64 sent_pts;
static unsigned char outbytes[] = {0, 0, 1, 0x65, 0x80};
static struct {
    int opened, closed, allocated, released, creates, receives, threads, frames;
    bool owned, receiving, reader, capture, queued;
    bool live[MAX_DMA];
    PIXEL_FORMAT_E last_venc_fmt;
    RK_U32 last_venc_profile;
    RK_U32 last_venc_vir_height;
    RK_U32 last_venc_level;
    RK_U32 last_venc_stream_cnt;
    RK_U32 last_venc_buf_size;
    RK_U32 last_venc_gop;
} state;

static uint32_t active_sizeimage(void)
{
    return driver_supports_nv12 ? (width * height * 3) / 2 : width * height * 2;
}

static uint32_t active_bpl(void)
{
    return driver_supports_nv12 ? width : width * 2;
}

int test_open(const char *path, int flags, ...)
{
    if (!strcmp(path, "/dev/v4l-subdev2")) {
        assert(!control_open);
        control_open = true;
        return CONTROL_FD;
    }
    assert(strcmp(path, "/dev/video0") == 0 && state.opened == 0);
    state.opened++;
    return CAPTURE_FD;
}

int test_close(int fd)
{
    if (fd == CONTROL_FD) {
        assert(control_open);
        control_open = false;
        return 0;
    }
    if (fd != CAPTURE_FD) return close(fd); /* real completion eventfd */
    assert(state.closed == 0);
    state.closed++;
    streaming_flag = false;  /* End the stream loop after one capture attempt. */
    return 0;
}

int test_usleep(useconds_t delay) { return 0; }

int test_select(int n, fd_set *readfds, fd_set *writefds, fd_set *exceptfds,
                struct timeval *timeout)
{
    assert(n == CAPTURE_FD + 1 && state.capture);
    /* Always keep CAPTURE_FD in select() even while 1 capture slot is pending
       in VENC so incoming raw frames are immediately recycled (DQBUF -> QBUF)
       back to rkcif's buf_head instead of starving ping-pong DMA. */
    assert(FD_ISSET(CAPTURE_FD, readfds));
    if (scenario == ASYNC_ENCODER && captured) {
        if (busy_recycled == 0) {
            /* First wake while VENC is still busy: deliver CAPTURE_FD only so
               the capture thread proves it recycles the raw buffer immediately. */
            FD_ZERO(readfds);
            FD_SET(CAPTURE_FD, readfds);
            return 1;
        }
        pthread_mutex_lock(&async_lock);
        allow_encode = true;
        pthread_cond_signal(&async_cond);
        pthread_mutex_unlock(&async_lock);
        FD_CLR(CAPTURE_FD, readfds);
        return select(n, readfds, NULL, NULL, timeout);
    }
    FD_ZERO(readfds);
    FD_SET(CAPTURE_FD, readfds);
    return 1;
}

int test_ioctl(int fd, unsigned long request, ...)
{
    va_list args;
    va_start(args, request);
    if (fd == CONTROL_FD) {
        switch (request) {
        case VIDIOC_SUBSCRIBE_EVENT:
            va_end(args);
            return 0;
        case VIDIOC_QUERY_DV_TIMINGS:
            va_end(args);
            errno = ERANGE;
            return -1;
        case VIDIOC_G_DV_TIMINGS: {
            struct v4l2_dv_timings *t = va_arg(args, struct v4l2_dv_timings *);
            memset(t, 0, sizeof(*t));
            t->bt.width = format_probe.ctrl_g_dv_w;
            t->bt.height = format_probe.ctrl_g_dv_h;
            va_end(args);
            return 0;
        }
        case VIDIOC_DQEVENT:
            va_end(args);
            should_exit = true;
            errno = ENODEV;
            return -1;
        default:
            abort();
        }
    }
    assert(fd == CAPTURE_FD);
    switch (request) {
    case VIDIOC_S_FMT: {
        struct v4l2_format *fmt = va_arg(args, struct v4l2_format *);
        if (fmt->fmt.pix_mp.pixelformat == V4L2_PIX_FMT_NV12 && !driver_supports_nv12) {
            va_end(args);
            errno = EINVAL;
            return -1;
        }
        fmt->fmt.pix_mp.num_planes = 1;
        fmt->fmt.pix_mp.plane_fmt[0].bytesperline = active_bpl();
        fmt->fmt.pix_mp.plane_fmt[0].sizeimage = scenario == OVERSIZED_DMA ? expected_pool_bytes + 1 : active_sizeimage();
        break;
    }
    case VIDIOC_REQBUFS: {
        struct v4l2_requestbuffers *req = va_arg(args, struct v4l2_requestbuffers *);
        assert(req->memory == V4L2_MEMORY_DMABUF);
        assert(req->count == (state.queued ? 0 : expected_buf_count));
        state.queued = req->count != 0;
        break;
    }
    case VIDIOC_QUERYBUF: {
        struct v4l2_buffer *buf = va_arg(args, struct v4l2_buffer *);
        assert(state.queued && buf->index < expected_buf_count);
        buf->m.planes[0].length = active_sizeimage();
        break;
    }
    case VIDIOC_QBUF: {
        struct v4l2_buffer *buf = va_arg(args, struct v4l2_buffer *);
        assert(state.queued && buf->m.planes[0].m.fd == 60 + (int)buf->index);
        if (state.capture && scenario == BAD_CAPTURE) {
            streaming_flag = false;
        } else if (state.capture && expected_pool_bytes != 6220800 && !captured) {
            /* Q1 skips 2 warmup frames after STREAMON before sending to VENC. */
            warmup_requeued++;
        } else if (state.capture && scenario == DROPPED_PTS) {
            dropped_requeued_mask |= 1 << buf->index;
            if (dropped_requeued_mask == ((1 << 1) | (1 << 2)))
                streaming_flag = false;
        } else if (state.capture && scenario == ASYNC_ENCODER) {
            pthread_mutex_lock(&async_lock);
            bool is_encoded = encoded;
            pthread_mutex_unlock(&async_lock);
            if (!is_encoded) {
                /* Busy-VENC recycle of a newer raw buffer (not slot 1 in VENC). */
                assert(buf->index == 2);
                busy_recycled++;
            } else {
                assert(buf->index == 1);
                streaming_flag = false;
            }
        }
        break;
    }
    case VIDIOC_STREAMON:
        assert(state.queued && !state.capture);
        state.capture = true;
        break;
    case VIDIOC_STREAMOFF:
        assert(state.capture);
        state.capture = false;
        break;
    case VIDIOC_DQBUF: {
        struct v4l2_buffer *buf = va_arg(args, struct v4l2_buffer *);
        assert(state.capture);
        dq_count++;
        if (scenario == DROPPED_PTS) {
            buf->index = dropped_sent_count == 0 ? 1 : 2;
        } else if (scenario == ASYNC_ENCODER && captured && busy_recycled == 0) {
            buf->index = 2;
        } else {
            buf->index = 1;
        }
        if (expected_pool_bytes == 6220800 || dq_count > 2) {
            captured = true;
        }
        buf->m.planes[0].m.fd = 99;  /* Requeue must use the slot's imported fd. */
        buf->m.planes[0].bytesused = active_sizeimage();
        if (scenario == BAD_CAPTURE) {
            buf->flags = V4L2_BUF_FLAG_ERROR;
            buf->m.planes[0].bytesused = 0;
        }
        break;
    }
    default:
        abort();
    }
    va_end(args);
    return 0;
}

MB_BLK RK_MPI_MB_GetMB(MB_POOL pool, RK_U64 size, RK_BOOL block)
{
    assert(pool == active_pool_id && size == expected_pool_bytes && block == RK_FALSE);
    int index = state.allocated;
    assert(index < (int)expected_buf_count);
    if (scenario == PARTIAL_DMA && index == 2)
        return NULL;
    state.live[index] = true;
    state.allocated++;
    return &blocks[index];
}

RK_S32 RK_MPI_MB_Handle2Fd(MB_BLK block)
{
    for (int i = 0; i < (int)expected_buf_count; i++)
        if (state.live[i] && block == &blocks[i])
            return 60 + i;
    abort();
}

MB_BLK RK_MPI_MMZ_Fd2Handle(RK_S32 fd)
{
    int index = fd - 60;
    assert(index >= 0 && index < (int)expected_buf_count && state.live[index]);
    return &blocks[index];
}

RK_S32 RK_MPI_MB_ReleaseMB(MB_BLK block)
{
    for (int i = 0; i < (int)expected_buf_count; i++) {
        if (state.live[i] && block == &blocks[i]) {
            state.live[i] = false;
            state.released++;
            return RK_SUCCESS;
        }
    }
    abort();
}

RK_S32 RK_MPI_MMZ_IsCacheable(MB_BLK blk)
{
    assert(blk == outbytes);
    return 1;
}

RK_S32 RK_MPI_MMZ_FlushCacheStart(MB_BLK blk, RK_U32 u32Offset, RK_U32 u32Length, RK_U32 u32Flags)
{
    assert(blk == outbytes && u32Flags == RK_MMZ_SYNC_READONLY && !delivered);
    assert(cache_start_calls < 2);
    cache_start_off[cache_start_calls] = u32Offset;
    cache_start_len[cache_start_calls] = u32Length;
    cache_start_calls++;
    cache_flushed = true;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_MMZ_FlushCacheEnd(MB_BLK blk, RK_U32 u32Offset, RK_U32 u32Length, RK_U32 u32Flags)
{
    assert(blk == outbytes && u32Flags == RK_MMZ_SYNC_READONLY && delivered);
    assert(cache_end_calls < 2);
    cache_end_off[cache_end_calls] = u32Offset;
    cache_end_len[cache_end_calls] = u32Length;
    cache_end_calls++;
    cache_flush_ended = true;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_GetRcParam(VENC_CHN ch, VENC_RC_PARAM_S *pstRcParam)
{
    assert(ch == 0 && pstRcParam != NULL);
    pstRcParam->s32FirstFrameStartQp = 26;
    pstRcParam->stParamH264.s32MaxReEncodeTimes = 2;
    pstRcParam->stParamH265.s32MaxReEncodeTimes = 2;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_SetRcParam(VENC_CHN ch, const VENC_RC_PARAM_S *pstRcParam)
{
    assert(ch == 0 && pstRcParam != NULL);
    if (expected_pool_bytes != 6220800) {
        /* Guard against RV1106 mpp_vcodec rejecting init QP < MinIQp! */
        assert(pstRcParam->s32FirstFrameStartQp >= 34 && pstRcParam->s32FirstFrameStartQp <= 48);
        assert(pstRcParam->stParamH264.u32MinIQp >= 34 && pstRcParam->stParamH264.s32MaxReEncodeTimes == 0);
    } else {
        assert(pstRcParam->stParamH264.s32MaxReEncodeTimes == 0 && pstRcParam->stParamH265.s32MaxReEncodeTimes == 0);
    }
    rc_configured = true;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_SetSuperFrameStrategy(VENC_CHN ch, const VENC_SUPERFRAME_CFG_S *pstSuperFrmParam)
{
    assert(ch == 0 && pstSuperFrmParam != NULL);
    assert(pstSuperFrmParam->enSuperFrmMode == SUPERFRM_NONE);
    assert(pstSuperFrmParam->enRcPriority == VENC_RC_PRIORITY_BITRATE_FIRST);
    superframe_configured = true;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_SetFrameLostStrategy(VENC_CHN ch, const VENC_FRAMELOST_S *pstFrmLostParam)
{
    assert(ch == 0 && pstFrmLostParam != NULL);
    assert(pstFrmLostParam->bFrmLostOpen == RK_FALSE);
    framelost_configured = true;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_GetH264Trans(VENC_CHN ch, VENC_H264_TRANS_S *pstTrans)
{
    assert(ch == 0 && pstTrans != NULL);
    pstTrans->u32TransMode = 0;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_SetH264Trans(VENC_CHN ch, const VENC_H264_TRANS_S *pstTrans)
{
    assert(ch == 0 && pstTrans != NULL && pstTrans->u32TransMode == 1);
    h264_trans_4x4 = true;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_RequestIDR(VENC_CHN ch, RK_BOOL bInstant)
{
    assert(ch == 0 && bInstant == RK_FALSE);
    idr_requested = true;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_CreateChn(VENC_CHN ch, const VENC_CHN_ATTR_S *attr)
{
    /* VENC must be created BEFORE VIDIOC_STREAMON so capture does not pile up stale frames during VENC init. */
    assert(ch == 0 && state.queued && !state.capture && !state.owned);
    state.creates++;
    active_venc_attr = *attr;
    state.last_venc_fmt = attr->stVencAttr.enPixelFormat;
    state.last_venc_profile = attr->stVencAttr.u32Profile;
    state.last_venc_vir_height = attr->stVencAttr.u32VirHeight;
    state.last_venc_level = attr->stVencAttr.stAttrH264e.u32Level;
    state.last_venc_stream_cnt = attr->stVencAttr.u32StreamBufCnt;
    state.last_venc_buf_size = attr->stVencAttr.u32BufSize;
    state.last_venc_gop = attr->stRcAttr.stH264Vbr.u32Gop;
    if (scenario == BUSY_CHANNEL)
        return RK_ERR_VENC_EXIST;
    state.owned = true;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_SetChnRefBufShareAttr(VENC_CHN ch, const VENC_CHN_REF_BUF_SHARE_S *pstShare)
{
    assert(ch == 0 && state.owned && pstShare != NULL && pstShare->bEnable == RK_TRUE);
    ref_buf_shared = true;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_GetChnAttr(VENC_CHN ch, VENC_CHN_ATTR_S *attr)
{
    assert(ch == 0 && state.owned && attr != NULL);
    *attr = active_venc_attr;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_SetChnAttr(VENC_CHN ch, const VENC_CHN_ATTR_S *attr)
{
    assert(ch == 0 && state.owned && attr != NULL);
    active_venc_attr = *attr;
    live_bitrate_updated = true;
    last_live_bitrate = attr->stVencAttr.enType == RK_VIDEO_ID_HEVC
        ? attr->stRcAttr.stH265Vbr.u32BitRate
        : attr->stRcAttr.stH264Vbr.u32BitRate;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_StartRecvFrame(VENC_CHN ch, const VENC_RECV_PIC_PARAM_S *params)
{
    assert(ch == 0 && state.owned && !state.receiving);
    state.receives++;
    if (scenario == RECEIVE_ERROR)
        return RK_FAILURE;
    state.receiving = true;
    return RK_SUCCESS;
}

int test_pthread_create(pthread_t *thread, const pthread_attr_t *attr,
                        void *(*routine)(void *), void *arg)
{
    if (routine == run_detect_format) {
        *thread = (pthread_t)2;
        return 0;
    }
    assert(state.receiving && !state.reader);
    state.threads++;
    if (scenario == THREAD_ERROR)
        return EAGAIN;
    state.reader = true;
    if (scenario == ASYNC_ENCODER || scenario == DROPPED_PTS) return pthread_create(thread, attr, routine, arg);
    *thread = (pthread_t)1;
    return 0;
}

int test_pthread_detach(pthread_t thread) { assert(thread == (pthread_t)2); return 0; }

int test_pthread_join(pthread_t thread, void **result)
{
    assert(state.reader);
    if (scenario == ASYNC_ENCODER || scenario == DROPPED_PTS) {
        int ret = pthread_join(thread, result);
        state.reader = false;
        return ret;
    }
    assert(thread == (pthread_t)1);
    state.reader = false;
    return 0;
}

RK_S32 RK_MPI_VENC_SendFrame(VENC_CHN ch, const VIDEO_FRAME_INFO_S *frame, RK_S32 ms)
{
    int expected_idx = scenario == STALE_DRAIN ? 2 :
                       (scenario == DROPPED_PTS ? (dropped_sent_count == 0 ? 1 : 2) : 1);
    assert(ch == 0 && state.receiving && state.reader && state.live[expected_idx]);
    assert(frame->stVFrame.pMbBlk == &blocks[expected_idx]);
    state.frames++;
    if (scenario == ASYNC_ENCODER) {
        video_request_keyframe();
        video_set_quality_factor(0.5f);
        pthread_mutex_lock(&async_lock);
        sent_pts = frame->stVFrame.u64PTS;
        pthread_mutex_unlock(&async_lock);
    } else if (scenario == DROPPED_PTS) {
        dropped_sent_count++;
        pthread_mutex_lock(&async_lock);
        /* Only record the 2nd frame's PTS: simulates VENC skipping frame 1. */
        if (dropped_sent_count == 2)
            sent_pts = frame->stVFrame.u64PTS;
        pthread_mutex_unlock(&async_lock);
    } else streaming_flag = false;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_StopRecvFrame(VENC_CHN ch)
{
    assert(ch == 0 && state.owned && state.receiving);
    state.receiving = false;
    return RK_SUCCESS;
}

RK_S32 RK_MPI_VENC_DestroyChn(VENC_CHN ch)
{
    assert(ch == 0 && state.owned && !state.receiving && !state.reader);
    state.owned = false;
    return RK_SUCCESS;
}

void video_send_format_report(void) {}
void RK_LOG(RK_S32 level, RK_S32 mod, const char *fmt, const char *func, RK_U32 line, ...) {}
RK_S32 RK_MPI_VENC_GetH264Vui(VENC_CHN ch, VENC_H264_VUI_S *vui) { return RK_FAILURE; }
RK_S32 RK_MPI_VENC_GetH265Vui(VENC_CHN ch, VENC_H265_VUI_S *vui) { return RK_FAILURE; }
RK_S32 RK_MPI_VENC_SetH264Vui(VENC_CHN ch, const VENC_H264_VUI_S *vui) { abort(); }
RK_S32 RK_MPI_VENC_SetH265Vui(VENC_CHN ch, const VENC_H265_VUI_S *vui) { abort(); }
RK_S32 RK_MPI_VENC_GetStream(VENC_CHN ch, VENC_STREAM_S *stream, RK_S32 ms) {
    assert((scenario == ASYNC_ENCODER || scenario == DROPPED_PTS) && stream->u32PackCount == 1);
    pthread_mutex_lock(&async_lock);
    while (!allow_encode) pthread_cond_wait(&async_cond, &async_lock);
    if (encoded) {
        pthread_mutex_unlock(&async_lock);
        usleep(1000);
        return RK_ERR_VENC_BUF_EMPTY;
    }
    assert(sent_pts);
    *stream->pstPack = (VENC_PACK_S){.pMbBlk=outbytes, .u32Offset=mock_pack_offset, .u32Len=5, .u64PTS=sent_pts, .bFrameEnd=RK_TRUE};
    encoded = true;
    pthread_mutex_unlock(&async_lock);
    return RK_SUCCESS;
}
RK_S32 RK_MPI_VENC_ReleaseStream(VENC_CHN ch, VENC_STREAM_S *stream) {
    assert(stream->pstPack->pMbBlk == outbytes && delivered && cache_flushed && cache_flush_ended);
    return RK_SUCCESS;
}
RK_VOID *RK_MPI_MB_Handle2VirAddr(MB_BLK block) { assert(block == outbytes); return outbytes; }
RK_U64 RK_MPI_MB_GetSize(MB_BLK block) { assert(block == outbytes); return sizeof(outbytes); }
int video_send_frame(const uint8_t *frame, ssize_t len, uint64_t pts) {
    assert((scenario == ASYNC_ENCODER || scenario == DROPPED_PTS) && cache_flushed && frame == outbytes && len == 5 && pts == sent_pts);
    delivered = true;
    return 0;
}

static void check(enum scenario test, const char *name, int allocated,
                  int creates, int receives, int threads, int frames)
{
    scenario = test;
    pool_available = (test != POOL_FAIL);
    allow_encode = encoded = delivered = captured = cache_flushed = cache_flush_ended = idr_requested = rc_configured = superframe_configured = framelost_configured = h264_trans_4x4 = ref_buf_shared = live_bitrate_updated = false;
    cache_start_calls = cache_end_calls = 0;
    memset(cache_start_off, 0, sizeof(cache_start_off));
    memset(cache_start_len, 0, sizeof(cache_start_len));
    memset(cache_end_off, 0, sizeof(cache_end_off));
    memset(cache_end_len, 0, sizeof(cache_end_len));
    last_live_bitrate = 0;
    dq_count = 0;
    warmup_requeued = 0;
    busy_recycled = 0;
    dropped_sent_count = 0;
    dropped_requeued_mask = 0;
    sent_pts = 0;
    memset(&state, 0, sizeof(state));
    detected_signal = streaming_flag = true;
    detected_width = width;
    detected_height = height;
    detected_fps = 30;
    alarm(5);
    run_video_stream(NULL);
    alarm(0);
    assert(streaming_stopped && state.opened == 1 && state.closed == 1);
    assert(!state.owned && !state.receiving && !state.reader && !state.capture && !state.queued);
    assert(state.allocated == allocated && state.released == allocated);
    assert(state.creates == creates && state.receives == receives);
    assert(state.threads == threads && state.frames == frames);
    printf("ok - %s\n", name);
    fflush(stdout);
}

int main(int argc, char **argv)
{
    assert(argc == 2);
    bool q1 = !strcmp(argv[1], "q1");
    driver_supports_nv12 = false;
    expected_pool_bytes = q1 ? 4177920 : 6220800;
    expected_buf_count = q1 ? 4 : 3;

    if (!q1) {
        assert(video_init(1.0f) != RK_SUCCESS && !system_ready && !control_open);
    }
    pool_available = true;
    assert(video_init(1.0f) == RK_SUCCESS && system_ready && control_open);

    check(BUSY_CHANNEL, "busy channel stays untouched", (int)expected_buf_count, 1, 0, 0, 0);
    check(RECEIVE_ERROR, "receive failure releases only the owned channel", (int)expected_buf_count, 1, 1, 0, 0);
    check(THREAD_ERROR, "reader creation failure stops reception and releases channel", (int)expected_buf_count, 1, 1, 1, 0);
    check(PARTIAL_DMA, "partial allocation releases exactly two DMA blocks", 2, 0, 0, 0, 0);
    check(SUCCESS, "one frame is sent and all resources are released", (int)expected_buf_count, 1, 1, 1, 1);

    if (q1) {
        check(POOL_FAIL, "Q1 cleans up when dynamic CMA pool creation fails", 0, 0, 0, 0, 0);
        mock_pack_offset = 386060;
        check(ASYNC_ENCODER, "Q1 recycles busy raw frames, syncs ring cache at exact u32Offset, disables superframe/framelost/RefBufShare on <=1080p", 4, 1, 1, 1, 1);
        assert(warmup_requeued == 2 && busy_recycled == 1 && dq_count == 4 && encoded && delivered && cache_flushed && cache_flush_ended && idr_requested && rc_configured && superframe_configured && framelost_configured && !ref_buf_shared && live_bitrate_updated && last_live_bitrate > 0);
        assert(cache_start_calls == 1 && cache_start_off[0] == 386060 && cache_start_len[0] == 5);
        assert(cache_end_calls == 1 && cache_end_off[0] == 386060 && cache_end_len[0] == 5);

        /* Ring wrap-around across 512 KiB boundary must issue two partial cache syncs. */
        mock_pack_offset = 512U * 1024U - 2U;
        check(ASYNC_ENCODER, "Q1 syncs wrap-around VENC ring packet across ring end and 0", 4, 1, 1, 1, 1);
        assert(cache_start_calls == 2 && cache_start_off[0] == 512U * 1024U - 2U && cache_start_len[0] == 2 && cache_start_off[1] == 0 && cache_start_len[1] == 3);
        assert(cache_end_calls == 2 && cache_end_off[0] == 512U * 1024U - 2U && cache_end_len[0] == 2 && cache_end_off[1] == 0 && cache_end_len[1] == 3);

        /* Out-of-ring offset must safely fall back to full DMABUF sync (0, 0). */
        mock_pack_offset = 2746496;
        check(ASYNC_ENCODER, "Q1 falls back to full DMABUF sync when u32Offset exceeds ring size", 4, 1, 1, 1, 1);
        assert(cache_start_calls == 1 && cache_start_off[0] == 0 && cache_start_len[0] == 0);
        assert(cache_end_calls == 1 && cache_end_off[0] == 0 && cache_end_len[0] == 0);

        check(BAD_CAPTURE, "Q1 skips a flagged capture buffer without submitting it to VENC", 4, 1, 1, 1, 0);

        width = 1920; height = 1080;
        check(SUCCESS, "Q1 1920x1080 YUYV uses Main profile (4x4 trans), 4-buffer pool, 2x512KiB stream ring, 20s GOP, no RefBufShare", 4, 1, 1, 1, 1);
        assert(warmup_requeued == 2 && !ref_buf_shared && h264_trans_4x4 && state.last_venc_fmt == RK_FMT_YUV422_YUYV &&
               state.last_venc_profile == H264E_PROFILE_MAIN && state.last_venc_vir_height == 1088 &&
               state.last_venc_level == 42 && state.last_venc_stream_cnt == 2 &&
               state.last_venc_buf_size == 512U * 1024U && state.last_venc_gop == 600);
        check(OVERSIZED_DMA, "Q1 rejects an oversized driver image before allocating DMA", 0, 0, 0, 0, 0);

        width = 1600; height = 1200;
        check(SUCCESS, "Q1 1600x1200 YUYV uses the same 4-buffer DMA pool", 4, 1, 1, 1, 1);

        width = 720; height = 1280;
        check(SUCCESS, "Q1 portrait 720x1280 YUYV uses the fast 4-buffer DMA pool", 4, 1, 1, 1, 1);
        assert(state.last_venc_fmt == RK_FMT_YUV422_YUYV && state.last_venc_vir_height == 1280 && state.last_venc_stream_cnt == 2);

        width = 3840; height = 2160;
        expected_pool_bytes = 3840U * 2160U * 2U;
        expected_buf_count = 3;
        check(SUCCESS, "Q1 3840x2160 4K YUYV uses 3-buffer pool, RefBufShare, level 5.1, and 4 MiB stream buffer cap", 3, 1, 1, 1, 1);
        assert(ref_buf_shared && state.last_venc_fmt == RK_FMT_YUV422_YUYV && state.last_venc_level == 51 && state.last_venc_stream_cnt == 1 && state.last_venc_buf_size == 4U * 1024U * 1024U);

        /* Verify LT7911D ERANGE disambiguation: 0x0 -> no_signal, >0 -> out_of_range. */
        memset(&format_probe, 0, sizeof(format_probe));
        should_exit = false;
        sub_dev_fd = CONTROL_FD;
        control_open = true;
        run_detect_format(NULL);
        assert(format_probe.reports == 1 && !format_probe.ready && !strcmp(format_probe.error, "no_signal"));
        printf("ok - Q1 maps LT7911D ERANGE with 0x0 timings to no_signal\n");

        memset(&format_probe, 0, sizeof(format_probe));
        format_probe.ctrl_g_dv_w = 4096;
        format_probe.ctrl_g_dv_h = 2160;
        should_exit = false;
        sub_dev_fd = CONTROL_FD;
        control_open = true;
        run_detect_format(NULL);
        assert(format_probe.reports == 1 && !format_probe.ready && !strcmp(format_probe.error, "out_of_range"));
        printf("ok - Q1 preserves out_of_range for non-zero unsupported timings\n");
    }
    return 0;
}
