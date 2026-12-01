#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <stdint.h>
#include "video.h"
#include "edid.h"
#include "ctrl.h"
#include "log.h"
#include "log_handler.h"

jetkvm_video_state_t state;
jetkvm_video_state_handler_t *video_state_handler = NULL;
jetkvm_rpc_handler_t *rpc_handler = NULL;
jetkvm_video_handler_t *video_handler = NULL;

void jetkvm_set_log_handler(jetkvm_log_handler_t *handler) {
    log_set_handler(handler);
}

void jetkvm_set_video_handler(jetkvm_video_handler_t *handler) {
    video_handler = handler;
}

void jetkvm_set_indev_handler(jetkvm_indev_handler_t *handler) {
    (void)handler;
}

void jetkvm_set_rpc_handler(jetkvm_rpc_handler_t *handler) {
    rpc_handler = handler;
}

void jetkvm_call_rpc_handler(const char *method, const char *params) {
    if (rpc_handler != NULL) {
        (*rpc_handler)(method, params);
    }
}

void jetkvm_set_video_state_handler(jetkvm_video_state_handler_t *handler) {
    video_state_handler = handler;
}

void video_report_format(bool ready, const char *error, u_int16_t width, u_int16_t height, double frame_per_second) {
    state.streaming = video_get_streaming_status();
    state.ready = ready;
    state.error = error;
    state.width = width;
    state.height = height;
    state.frame_per_second = frame_per_second;
    if (video_state_handler != NULL) {
        (*video_state_handler)(&state);
    }
}

void video_send_format_report() {
    state.streaming = video_get_streaming_status();
    if (video_state_handler != NULL) {
        (*video_state_handler)(&state);
    }
}

int video_send_frame(const uint8_t *frame, ssize_t len, uint64_t pts_us) {
    if (video_handler != NULL) {
        (*video_handler)(frame, len, pts_us);
    } else {
        log_error("video handler is not set");
    }
    return 0;
}

static int hex_to_bytes(const char *hex_str, uint8_t *bytes, size_t max_len) {
    size_t hex_len = strnlen(hex_str, 4096);
    if (hex_len % 2 != 0 || hex_len / 2 > max_len) {
        return -1;
    }
    for (size_t i = 0; i < hex_len; i += 2) {
        char byte_str[3] = {hex_str[i], hex_str[i + 1], '\0'};
        char *end_ptr;
        long value = strtol(byte_str, &end_ptr, 16);
        if (*end_ptr != '\0' || value < 0 || value > 255) {
            return -1;
        }
        bytes[i / 2] = (uint8_t)value;
    }
    return (int)(hex_len / 2);
}

static const char *bytes_to_hex(const uint8_t *bytes, size_t len) {
    if (bytes == NULL || len == 0) {
        return NULL;
    }
    char *hex_str = malloc(2 * len + 1);
    if (hex_str == NULL) {
        return NULL;
    }
    for (size_t i = 0; i < len; i++) {
        snprintf(hex_str + (2 * i), 3, "%02x", bytes[i]);
    }
    hex_str[2 * len] = '\0';
    return hex_str;
}

/* Headless no-op stubs for JetKVM local screen API (no LVGL linked). */
void jetkvm_ui_set_var(const char *name, const char *value) { (void)name; (void)value; }
const char *jetkvm_ui_get_var(const char *name) { (void)name; return ""; }
void jetkvm_ui_init(u_int16_t rotation) { (void)rotation; }
void jetkvm_ui_tick() {}
void jetkvm_ui_set_rotation(u_int16_t rotation) { (void)rotation; }
const char *jetkvm_ui_get_current_screen() { return ""; }
void jetkvm_ui_load_screen(const char *obj_name) { (void)obj_name; }
int jetkvm_ui_set_text(const char *obj_name, const char *text) { (void)obj_name; (void)text; return 0; }
void jetkvm_ui_set_image(const char *obj_name, const char *image_name) { (void)obj_name; (void)image_name; }
void jetkvm_ui_add_state(const char *obj_name, const char *state_name) { (void)obj_name; (void)state_name; }
void jetkvm_ui_clear_state(const char *obj_name, const char *state_name) { (void)obj_name; (void)state_name; }
int jetkvm_ui_add_flag(const char *obj_name, const char *flag_name) { (void)obj_name; (void)flag_name; return 0; }
int jetkvm_ui_clear_flag(const char *obj_name, const char *flag_name) { (void)obj_name; (void)flag_name; return 0; }
void jetkvm_ui_fade_in(const char *obj_name, u_int32_t duration) { (void)obj_name; (void)duration; }
void jetkvm_ui_fade_out(const char *obj_name, u_int32_t duration) { (void)obj_name; (void)duration; }
void jetkvm_ui_set_opacity(const char *obj_name, u_int8_t opacity) { (void)obj_name; (void)opacity; }
const char *jetkvm_ui_get_lvgl_version() { return "headless"; }
const char *jetkvm_ui_event_code_to_name(int code) { (void)code; return ""; }

void jetkvm_video_start() { video_start_streaming(); }
void jetkvm_video_stop() { video_stop_streaming(); }
uint8_t jetkvm_video_get_streaming_status() { return video_get_streaming_status(); }

int jetkvm_video_set_quality_factor(float quality_factor) {
    if (quality_factor <= 0) {
        return -1;
    }
    video_set_quality_factor(quality_factor);
    return 0;
}

float jetkvm_video_get_quality_factor() { return video_get_quality_factor(); }

int jetkvm_video_set_codec_type(int codec_type) {
    if (codec_type < 0 || codec_type > 1) {
        return -1;
    }
    video_set_codec_type(codec_type);
    return 0;
}

int jetkvm_video_get_codec_type() { return video_get_codec_type(); }

void jetkvm_video_request_keyframe() { video_request_keyframe(); }

int jetkvm_video_set_edid(const char *edid_hex) {
    uint8_t edid[256];
    int edid_len = hex_to_bytes(edid_hex, edid, 256);
    if (edid_len < 0) {
        return -1;
    }
    return set_edid(edid, edid_len);
}

char *jetkvm_video_get_edid_hex() {
    uint8_t edid[256];
    int edid_len = get_edid(edid, 256);
    if (edid_len < 0) {
        return NULL;
    }
    return (char *)bytes_to_hex(edid, edid_len);
}

jetkvm_video_state_t *jetkvm_video_get_status() { return &state; }
char *jetkvm_video_log_status() { return (char *)videoc_log_status(); }
int jetkvm_video_init(float factor) { return video_init(factor); }
void jetkvm_video_shutdown() { video_shutdown(); }

void jetkvm_crash() {
    volatile int *p = 0;
    *p = 0;
}
