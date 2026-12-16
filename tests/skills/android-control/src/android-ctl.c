#define _POSIX_C_SOURCE 200809L

#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <math.h>
#include <netdb.h>
#include <poll.h>
#include <signal.h>
#include <stdarg.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#define RESPONSE_LIMIT (16 * 1024 * 1024)
#define HEADER_LIMIT (32 * 1024)
#define SAME(a, b) (strcmp((a), (b)) == 0)

typedef struct {
    char *text;
    size_t length;
    size_t capacity;
} Buffer;

typedef struct {
    char *const *next;
    int count;
} Args;

typedef struct {
    const char *out;
    const char *width;
    bool som;
    const char *grid;
} ScreenshotOptions;

typedef struct {
    int status;
    Buffer bytes;
    size_t body_offset;
    char *header_text;
    struct { const char *name, *value; } headers[64];
    size_t header_count;
} Response;

static const char *base_url = "http://10.0.2.2:15338";
static const char *session_id = "";
static double client_timeout = 75;

static void json_string(Buffer *buffer, const char *value);
static _Noreturn void fail(const char *code, const char *message);

static void reserve(Buffer *buf, size_t extra) {
    if (extra > RESPONSE_LIMIT - buf->length)
        fail("response_too_large", "Request or response exceeds the client size limit.");
    size_t needed = buf->length + extra + 1;
    if (needed <= buf->capacity) return;
    size_t capacity = buf->capacity ? buf->capacity : 256;
    while (capacity < needed) capacity *= 2;
    char *p = realloc(buf->text, capacity);
    if (!p) exit(1);
    buf->text = p;
    buf->capacity = capacity;
}

static void append_bytes(Buffer *buf, const void *bytes, size_t length) {
    reserve(buf, length);
    memcpy(buf->text + buf->length, bytes, length);
    buf->length += length;
    buf->text[buf->length] = '\0';
}

static void append(Buffer *buf, const char *text) {
    append_bytes(buf, text, strlen(text));
}

static void format(Buffer *buf, const char *fmt, ...) {
    va_list args;
    va_start(args, fmt);
    va_list count;
    va_copy(count, args);
    int n = vsnprintf(NULL, 0, fmt, count);
    va_end(count);
    if (n < 0) exit(1);
    reserve(buf, (size_t)n);
    vsnprintf(buf->text + buf->length, buf->capacity - buf->length, fmt, args);
    va_end(args);
    buf->length += (size_t)n;
}

static void json_string(Buffer *buf, const char *value) {
    append(buf, "\"");
    for (const unsigned char *p = (const unsigned char *)value; *p; p++) {
        if (*p == '"' || *p == '\\') append(buf, "\\");
        if (*p < 32) format(buf, "\\u%04x", (unsigned)*p);
        else append_bytes(buf, p, 1);
    }
    append(buf, "\"");
}

static _Noreturn void fail(const char *code, const char *message) {
    Buffer out = {0};
    format(&out, "{\"ok\":false,\"error\":\"%s\",\"message\":", code);
    json_string(&out, message);
    append(&out, "}");
    puts(out.text);
    free(out.text);
    exit(1);
}

static _Noreturn void bad_request(const char *message) {
    fail("bad_request", message);
}

static void field(Buffer *buf, const char *key) {
    if (buf->text[buf->length - 1] != '{') append(buf, ",");
    format(buf, "\"%s\":", key);
}

static void string_field(Buffer *buf, const char *key, const char *value) {
    field(buf, key);
    json_string(buf, value);
}

static void raw_field(Buffer *buf, const char *key, const char *value) {
    field(buf, key);
    append(buf, value);
}

static void bool_field(Buffer *buf, const char *key, bool value) {
    raw_field(buf, key, value ? "true" : "false");
}

static bool nonempty(const char *s) { return s && *s; }

static void optional_string(Buffer *buf, const char *key, const char *value) {
    if (nonempty(value)) string_field(buf, key, value);
}

static double number(const char *value) {
    char *end;
    errno = 0;
    double result = strtod(value, &end);
    if (!*value || *end || errno || !isfinite(result)) bad_request("Expected a number.");
    return result;
}

static void number_field(Buffer *buf, const char *key, double value) {
    field(buf, key);
    format(buf, "%.17g", value);
}

static void optional_number(Buffer *buf, const char *key, const char *value) {
    if (nonempty(value)) number_field(buf, key, number(value));
}

static void parse_values(const char *text, double *values, size_t count) {
    for (size_t i = 0; i < count; i++) {
        char *end;
        errno = 0;
        values[i] = strtod(text, &end);
        if (end == text) bad_request("Expected a numeric coordinate.");
        while (*end == ' ' || *end == '\t') end++;
        if (errno || !isfinite(values[i]) || *end != (i + 1 == count ? '\0' : ','))
            bad_request("Expected comma-separated numeric coordinates.");
        text = end + 1;
    }
}

static void coordinates(Buffer *buf, const char *text, const char *x, const char *y) {
    double pair[2];
    parse_values(text, pair, 2);
    number_field(buf, x, pair[0]);
    number_field(buf, y, pair[1]);
}

static void encode_query(Buffer *buf, const char *text) {
    for (const unsigned char *p = (const unsigned char *)text; *p; p++) {
        if (isalnum(*p) || strchr("._~-", *p)) append_bytes(buf, p, 1);
        else format(buf, "%%%02X", (unsigned)*p);
    }
}

static long long monotonic_ms(void) {
    struct timespec now;
    clock_gettime(CLOCK_MONOTONIC, &now);
    return (long long)now.tv_sec * 1000 + now.tv_nsec / 1000000;
}

static int ready(int fd, short events, long long deadline) {
    struct pollfd poll_fd = {fd, events, 0};
    for (;;) {
        long long remaining = deadline - monotonic_ms();
        if (remaining <= 0) { errno = ETIMEDOUT; return -1; }
        int n = poll(&poll_fd, 1, remaining > INT_MAX ? INT_MAX : (int)remaining);
        if (n > 0) return 0;
        if (n == 0) { errno = ETIMEDOUT; return -1; }
        if (errno != EINTR) return -1;
    }
}

static _Noreturn void transport_failure(void) {
    if (errno == ETIMEDOUT)
        fail("client_timeout", "Device control request exceeded its client deadline.");
    fail("connection_failed", "DeviceControlServer connection failed or closed before the complete response.");
}

static int dial(const char *host, const char *port, long long deadline) {
    struct addrinfo hints = {.ai_family = AF_UNSPEC, .ai_socktype = SOCK_STREAM};
    struct addrinfo *list;
    if (getaddrinfo(host, port, &hints, &list) != 0)
        fail("connection_failed", "Cannot resolve DeviceControlServer host or port.");
    int fd = -1;
    int last_error = ECONNREFUSED;
    for (struct addrinfo *a = list; a; a = a->ai_next) {
        fd = socket(a->ai_family, a->ai_socktype, a->ai_protocol);
        if (fd < 0) continue;
        if (fcntl(fd, F_SETFL, O_NONBLOCK) == 0) {
            if (connect(fd, a->ai_addr, a->ai_addrlen) == 0) break;
            if (errno == EINPROGRESS && ready(fd, POLLOUT, deadline) == 0) {
                int error = 0;
                socklen_t size = sizeof(error);
                if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &error, &size) == 0) {
                    if (!error) break;
                    errno = error;
                }
            }
        }
        last_error = errno;
        close(fd);
        fd = -1;
        if (last_error == ETIMEDOUT) break;
    }
    freeaddrinfo(list);
    errno = last_error;
    return fd;
}

static void send_all(int fd, const Buffer *request, long long deadline) {
    size_t sent = 0;
    while (sent < request->length) {
        if (ready(fd, POLLOUT, deadline) < 0) transport_failure();
        ssize_t n = send(fd, request->text + sent, request->length - sent, 0);
        if (n > 0) sent += (size_t)n;
        else if (n == 0 || (errno != EINTR && errno != EAGAIN && errno != EWOULDBLOCK))
            transport_failure();
    }
}

static const char *header(const Response *response, const char *name) {
    for (size_t i = 0; i < response->header_count; i++) {
        if (strcasecmp(name, response->headers[i].name) == 0) return response->headers[i].value;
    }
    return "";
}

static void parse_headers(Response *response) {
    response->header_text = strndup(response->bytes.text, response->body_offset);
    if (!response->header_text) exit(1);
    char *line = response->header_text;
    if (sscanf(line, "HTTP/%*u.%*u %d", &response->status) != 1 ||
        response->status < 100 || response->status > 599)
        fail("invalid_response", "Invalid HTTP status line.");
    char *end = strstr(line, "\r\n");
    while (end && end[2] != '\r') {
        line = end + 2;
        end = strstr(line, "\r\n");
        if (!end || end == line || response->header_count == 64)
            fail("invalid_response", "Invalid HTTP headers.");
        *end = '\0';
        char *colon = strchr(line, ':');
        if (!colon) fail("invalid_response", "Invalid HTTP header.");
        *colon++ = '\0';
        while (*colon == ' ' || *colon == '\t') colon++;
        response->headers[response->header_count].name = line;
        response->headers[response->header_count++].value = colon;
    }
}

static Response request(const char *method, const char *path, const Buffer *body, double timeout) {
    if (strncmp(base_url, "http://", 7) != 0)
        bad_request("DeviceControlServer URL must start with http://.");
    const char *authority = base_url + 7;
    const char *suffix = strchr(authority, '/');
    size_t authority_len = suffix ? (size_t)(suffix - authority) : strlen(authority);
    char *host = strndup(authority, authority_len);
    if (!host) exit(1);
    if (!*host || strpbrk(host, " \t\r\n@?#") ||
        (suffix && strpbrk(suffix, " \t\r\n?#")) || strpbrk(session_id, "\r\n"))
        bad_request("Invalid server URL or session header.");
    Buffer wire = {0};
    size_t prefix_len = suffix ? strlen(suffix) : 0;
    if (prefix_len && suffix[prefix_len - 1] == '/') prefix_len--;
    format(&wire, "%s %.*s%s HTTP/1.1\r\nHost: %s\r\n"
        "Accept: image/jpeg, application/json\r\nConnection: close\r\n",
        method, (int)prefix_len, suffix ? suffix : "", path, host);
    if (nonempty(session_id)) format(&wire, "X-Mass-Session-Id: %s\r\n", session_id);
    if (body) format(&wire, "Content-Type: application/json; charset=utf-8\r\nContent-Length: %zu\r\n", body->length);
    append(&wire, "\r\n");
    if (body) append_bytes(&wire, body->text, body->length);

    const char *port = "80";
    char *hostname = host;
    char *separator;
    if (*host == '[') {
        separator = strchr(host, ']');
        if (!separator || (separator[1] && separator[1] != ':')) bad_request("Invalid IPv6 server URL.");
        *separator = '\0';
        hostname++;
        separator++;
    } else {
        separator = strchr(host, ':');
    }
    if (separator && *separator == ':') {
        *separator = '\0';
        port = separator + 1;
        if (!*port || strspn(port, "0123456789") != strlen(port)) bad_request("Invalid server port.");
    }
    long long deadline = monotonic_ms() + (long long)(timeout * 1000);
    int fd = dial(hostname, port, deadline);
    free(host);
    if (fd < 0) transport_failure();
    send_all(fd, &wire, deadline);
    free(wire.text);

    Response response = {0};
    size_t content_length = 0;
    bool has_length = false;
    for (;;) {
        if (ready(fd, POLLIN, deadline) < 0) transport_failure();
        char chunk[16384];
        ssize_t n = recv(fd, chunk, sizeof(chunk), 0);
        if (n < 0) {
            if (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK) continue;
            transport_failure();
        }
        if (n == 0) break;
        append_bytes(&response.bytes, chunk, (size_t)n);
        if (!response.body_offset) {
            char *boundary = strstr(response.bytes.text, "\r\n\r\n");
            if (!boundary) {
                if (response.bytes.length >= HEADER_LIMIT)
                    fail("invalid_response", "HTTP headers exceed the client size limit.");
                continue;
            }
            response.body_offset = (size_t)(boundary - response.bytes.text) + 4;
            if (response.body_offset > HEADER_LIMIT) fail("invalid_response", "HTTP headers exceed the client size limit.");
            parse_headers(&response);
            if (nonempty(header(&response, "Transfer-Encoding")))
                fail("invalid_response", "DeviceControlServer response requires Content-Length or connection close.");
            const char *length = header(&response, "Content-Length");
            if (nonempty(length)) {
                char *end;
                unsigned long parsed = strtoul(length, &end, 10);
                if (*end || parsed > RESPONSE_LIMIT - response.body_offset)
                    fail("invalid_response", "Invalid or oversized HTTP Content-Length.");
                content_length = parsed;
                has_length = true;
            }

        }
        if (has_length && response.bytes.length - response.body_offset >= content_length) break;
    }
    close(fd);
    if (!response.body_offset || (has_length && response.bytes.length - response.body_offset != content_length)) {
        errno = ECONNRESET;
        transport_failure();
    }
    return response;
}

static int print_response(const Response *response, const char *empty_error) {
    size_t length = response->bytes.length - response->body_offset;
    if (length) {
        fwrite(response->bytes.text + response->body_offset, 1, length, stdout);
        putchar('\n');
    } else {
        printf("{\"ok\":false,\"error\":\"%s\",\"http_status\":%d}\n", empty_error, response->status);
    }
    return response->status == 200 && length ? 0 : 1;
}

static bool make_parent(const char *path) {
    char *copy = strdup(path);
    if (!copy) return false;
    bool ok = true;
    for (char *slash = copy + 1; (slash = strchr(slash, '/')) != NULL; slash++) {
        *slash = '\0';
        if (mkdir(copy, 0777) < 0 && errno != EEXIST) { ok = false; break; }
        *slash = '/';
    }
    free(copy);
    return ok;
}

static bool write_file(const char *path, const char *bytes, size_t length) {
    Buffer temp = {0};
    format(&temp, "%s.XXXXXX", path);
    int fd = mkstemp(temp.text);
    if (fd < 0) { free(temp.text); return false; }
    FILE *file = fdopen(fd, "wb");
    bool complete = false;
    if (file) {
        complete = fwrite(bytes, 1, length, file) == length;
        if (fclose(file) != 0) complete = false;
    } else {
        close(fd);
    }
    bool ok = complete && rename(temp.text, path) == 0;
    if (!ok) unlink(temp.text);
    free(temp.text);
    return ok;
}

static long int_header(const Response *response, const char *name) {
    return strtol(header(response, name), NULL, 10);
}

static int save_screenshot(const Response *response, const char *out, bool changed) {
    if (response->status != 200) return print_response(response, "screenshot_failed");
    if (strncasecmp(header(response, "Content-Type"), "image/jpeg", 10) != 0)
        fail("screenshot_failed", "Expected a JPEG response from DeviceControlServer.");
    const char *bytes = response->bytes.text + response->body_offset;
    size_t length = response->bytes.length - response->body_offset;
    if (length < 4 || (unsigned char)bytes[0] != 0xff || (unsigned char)bytes[1] != 0xd8 ||
        (unsigned char)bytes[length - 2] != 0xff || (unsigned char)bytes[length - 1] != 0xd9)
        fail("screenshot_failed", "Incomplete JPEG response from DeviceControlServer.");

    char ring_path[40];
    const char *slot_path = ".android-ctl/.slot";
    int ring_lock = -1;
    unsigned slot = 0;
    if (!nonempty(out)) {
        if (!make_parent(slot_path)) fail("screenshot_write_failed", "Cannot create screenshot directory.");
        ring_lock = open(".android-ctl/.lock", O_CREAT | O_RDWR, 0600);
        struct flock lock = {.l_type = F_WRLCK, .l_whence = SEEK_SET};
        if (ring_lock < 0 || fcntl(ring_lock, F_SETLKW, &lock) < 0)
            fail("screenshot_write_failed", "Cannot lock screenshot rotation.");
        FILE *slot_file = fopen(slot_path, "r");
        if (slot_file) {
            if (fscanf(slot_file, "%u", &slot) != 1) slot = 0;
            fclose(slot_file);
        }
        slot %= 10;
        snprintf(ring_path, sizeof(ring_path), ".android-ctl/screen-%u.jpg", slot);
        out = ring_path;
    }
    if (!make_parent(out) || !write_file(out, bytes, length))
        fail("screenshot_write_failed", "Cannot save screenshot to the requested path.");
    if (ring_lock >= 0) {
        char next = (char)('0' + ((slot + 1) % 10));
        if (!write_file(slot_path, &next, 1))
            fail("screenshot_write_failed", "Cannot update screenshot rotation.");
        close(ring_lock);
    }

    Buffer result = {0};
    append(&result, "{\"ok\":true");
    optional_string(&result, "frame_id", header(response, "X-Mass-Frame-Id"));
    string_field(&result, "path", out);
    if (changed) {
        bool_field(&result, "changed", true);
        number_field(&result, "elapsed_ms", int_header(response, "X-Mass-Elapsed-Ms"));
    }
    string_field(&result, "media_type", "image/jpeg");
    number_field(&result, "size", (double)length);
    long w = int_header(response, "X-Mass-Width"), h = int_header(response, "X-Mass-Height");
    long sw = int_header(response, "X-Mass-Screen-Width"), sh = int_header(response, "X-Mass-Screen-Height");
    number_field(&result, "image_width", w);
    number_field(&result, "image_height", h);
    number_field(&result, "width", w);
    number_field(&result, "height", h);
    string_field(&result, "package", header(response, "X-Mass-Package"));
    bool ime = SAME(header(response, "X-Mass-Ime-Visible"), "true");
    bool grid = SAME(header(response, "X-Mass-Grid"), "true");
    bool_field(&result, "ime_visible", ime);
    bool_field(&result, "som", SAME(header(response, "X-Mass-Som"), "true"));
    bool_field(&result, "grid", grid);
    if (sw && sh) {
        number_field(&result, "screen_width", sw);
        number_field(&result, "screen_height", sh);
    }
    const char *snapshot_id = header(response, "X-Mass-Snapshot-Id");
    if (*snapshot_id) {
        string_field(&result, "snapshot_id", snapshot_id);
        number_field(&result, "node_count", int_header(response, "X-Mass-Nodes"));
    }
    if (ime) string_field(&result, "ime_notice", "Soft keyboard (IME) is visible.");
    string_field(&result, "tip",
        grid ? "Use --norm 0..1000 from grid labels (never image_width/height pixels)."
             : "Use --norm 0..1000 for tap/long-press/input (never image_width/height pixels).");
    append(&result, "}");
    puts(result.text);
    free(result.text);
    return 0;
}

static void help(void) {
    puts(
        "usage: android-ctl [--url HTTP_URL] [--session ID] [--timeout SEC] <command> [args]\n"
        "  status\n"
        "  ui [--all] [--max-nodes 120]\n"
        "  screenshot [--out PATH] [--max-width 900] [--som] [--grid|--no-grid]\n"
        "  tap | long-press [--ref N] [--snapshot ID] [--text T] [--id ID] [--xy x,y] [--norm x,y] [--ms N]\n"
        "  swipe x1,y1 x2,y2 [--ms N] [--fling] [--hold-ms N]\n"
        "  scroll up|down|left|right [--distance 0.5] [--ms N] [--fling] [--hold-ms N]\n"
        "         [--ref N] [--snapshot ID] [--until-text T] [--max-steps 6]\n"
        "  input <text> [--ref N] [--snapshot ID] [--xy x,y] [--norm x,y] [--clear] [--enter]\n"
        "  key back|home|recents|notifications|quick-settings|enter\n"
        "  app list [--query Q] | app open <target> | app current | app return\n"
        "  wait [--text T] [--pkg P] [--idle] [--timeout SEC]\n"
        "  notify [send] [TITLE] [BODY] [--title T] [--body B] [--priority low|default|high]\n"
        "         [--tag TAG] [--id N] [--ongoing] [--no-auto-cancel]\n"
        "  notify cancel [--id N|--tag TAG|--all]\n"
        "  batch --tap x,y [--delay-ms N] [--tap x,y] [--delay-ms N] --screenshot [screenshot options]\n"
        "  wait-change --since FRAME_ID --region left,top,right,bottom [--timeout SEC] [screenshot options]");
    exit(0);
}

static const char *take(Args *args) {
    if (args->count == 0) bad_request("Missing command or option argument. See android-ctl --help.");
    args->count--;
    return *args->next++;
}

static const char *option(Args *args) {
    const char *arg = take(args);
    if (SAME(arg, "--help") || SAME(arg, "-h")) help();
    return arg;
}

static bool screenshot_option(Args *args, ScreenshotOptions *shot, const char *arg) {
    if (SAME(arg, "--out")) shot->out = take(args);
    else if (SAME(arg, "--max-width")) shot->width = take(args);
    else if (SAME(arg, "--som")) shot->som = true;
    else if (SAME(arg, "--grid")) shot->grid = "true";
    else if (SAME(arg, "--no-grid")) shot->grid = "false";
    else return false;
    return true;
}

static void screenshot_fields(Buffer *body, const ScreenshotOptions *shot) {
    bool_field(body, "som", shot->som);
    number_field(body, "max_width", shot->width ? number(shot->width) : 900);
    if (shot->grid) raw_field(body, "grid", shot->grid);
}

static void tap_or_input(Args args, Buffer *body, const char *command) {
    bool input = SAME(command, "input"), clear = false, enter = false;
    const char *ref = NULL, *snapshot = NULL, *text = NULL, *id = NULL, *xy = NULL, *norm = NULL;
    const char *duration = SAME(command, "long-press") ? "800" : NULL;
    while (args.count) {
        const char *arg = option(&args);
        if (SAME(arg, "--ref")) ref = take(&args);
        else if (SAME(arg, "--snapshot")) snapshot = take(&args);
        else if (SAME(arg, "--xy")) xy = take(&args);
        else if (SAME(arg, "--norm")) norm = take(&args);
        else if (input && SAME(arg, "--clear")) clear = true;
        else if (input && SAME(arg, "--enter")) enter = true;
        else if (!input && SAME(arg, "--text")) text = take(&args);
        else if (!input && SAME(arg, "--id")) id = take(&args);
        else if (!input && SAME(arg, "--ms")) duration = take(&args);
        else if (input && text == NULL) text = arg;
        else bad_request("Unexpected tap, long-press, or input argument.");
    }
    if (input) {
        if (!text) bad_request("Provide text to input.");
        string_field(body, "text", text);
        bool_field(body, "clear", clear);
        bool_field(body, "enter", enter);
    } else {
        if (!(nonempty(ref) || nonempty(text) || nonempty(id) || nonempty(xy) || nonempty(norm)))
            bad_request("Provide one of --ref, --text, --id, --xy, or --norm.");
        optional_string(body, "text", text);
        optional_string(body, "id", id);
        optional_number(body, "duration_ms", duration);
    }
    optional_number(body, "ref", ref);
    optional_string(body, "snapshot_id", snapshot);
    if (nonempty(xy)) coordinates(body, xy, "x", "y");
    if (nonempty(norm)) coordinates(body, norm, "norm_x", "norm_y");
}

static void swipe_or_scroll(Args args, Buffer *body, bool scroll) {
    const char *first = option(&args), *distance = "0.5", *duration = NULL, *hold = NULL;
    const char *ref = NULL, *snapshot = NULL, *until_text = NULL, *max_steps = NULL;
    bool fling = false;
    if (scroll) string_field(body, "direction", first);
    else {
        coordinates(body, first, "x1", "y1");
        coordinates(body, option(&args), "x2", "y2");
    }
    while (args.count) {
        const char *arg = option(&args);
        if (SAME(arg, "--ms")) duration = take(&args);
        else if (SAME(arg, "--fling")) fling = true;
        else if (SAME(arg, "--hold-ms")) hold = take(&args);
        else if (scroll && SAME(arg, "--distance")) distance = take(&args);
        else if (scroll && SAME(arg, "--ref")) ref = take(&args);
        else if (scroll && SAME(arg, "--snapshot")) snapshot = take(&args);
        else if (scroll && SAME(arg, "--until-text")) until_text = take(&args);
        else if (scroll && SAME(arg, "--max-steps")) max_steps = take(&args);
        else bad_request("Unexpected swipe or scroll argument.");
    }
    bool_field(body, "fling", fling);
    optional_number(body, "duration_ms", duration);
    optional_number(body, "hold_end_ms", hold);
    if (scroll) {
        number_field(body, "distance", number(distance));
        optional_number(body, "ref", ref);
        optional_string(body, "snapshot_id", snapshot);
        optional_string(body, "until_text", until_text);
        optional_number(body, "max_steps", max_steps);
    }
}

static bool notify_command(Args args, Buffer *body) {
    bool cancel = false, ongoing = false, auto_cancel = true, all = false;
    const char *title = "", *message = "", *priority = "default", *tag = NULL, *id = NULL;
    int positional = 0;
    if (args.count && (SAME(*args.next, "send") || SAME(*args.next, "cancel")))
        cancel = SAME(take(&args), "cancel");
    while (args.count) {
        const char *arg = option(&args);
        if (SAME(arg, "--cancel")) cancel = true;
        else if (SAME(arg, "--title") || SAME(arg, "-t")) title = take(&args);
        else if (SAME(arg, "--body") || SAME(arg, "--text") || SAME(arg, "--message") || SAME(arg, "-b"))
            message = take(&args);
        else if (SAME(arg, "--priority") || SAME(arg, "-p")) priority = take(&args);
        else if (SAME(arg, "--tag")) tag = take(&args);
        else if (SAME(arg, "--id")) id = take(&args);
        else if (SAME(arg, "--ongoing")) ongoing = true;
        else if (SAME(arg, "--no-auto-cancel")) auto_cancel = false;
        else if (SAME(arg, "--all")) all = true;
        else if (cancel || strncmp(arg, "--", 2) == 0) bad_request("Unexpected notify argument.");
        else if (positional == 0 && !*title) { title = arg; positional = 1; }
        else if (positional <= 1 && !*message) { message = arg; positional = 2; }
        else bad_request("Too many positional arguments for notify.");
    }
    if (cancel) {
        if (all) bool_field(body, "all", true);
    } else {
        if (!*title && !*message) bad_request("Provide a notification title or body.");
        string_field(body, "title", title);
        string_field(body, "body", message);
        string_field(body, "priority", priority);
        bool_field(body, "ongoing", ongoing);
        bool_field(body, "auto_cancel", auto_cancel);
    }
    optional_string(body, "tag", tag);
    optional_number(body, "id", id);
    return cancel;
}

static double wait_command(Args args, Buffer *body, ScreenshotOptions *shot) {
    const char *since = NULL, *region = NULL, *text = NULL, *package = NULL;
    bool idle = false;
    double timeout = 10;
    while (args.count) {
        const char *arg = option(&args);
        if (SAME(arg, "--timeout")) timeout = number(take(&args));
        else if (shot && SAME(arg, "--since")) since = take(&args);
        else if (shot && SAME(arg, "--region")) region = take(&args);
        else if (!shot && SAME(arg, "--text")) text = take(&args);
        else if (!shot && SAME(arg, "--pkg")) package = take(&args);
        else if (!shot && SAME(arg, "--idle")) idle = true;
        else if (!(shot && screenshot_option(&args, shot, arg))) bad_request("Unexpected wait argument.");
    }
    if (shot) {
        if (!nonempty(since) || !nonempty(region)) bad_request("Provide --since and --region.");
        if (timeout < 1 || timeout > 30) bad_request("wait-change timeout must be from 1 to 30 seconds.");
        double rect[4];
        parse_values(region, rect, 4);
        string_field(body, "since", since);
        field(body, "region");
        format(body, "[%.17g,%.17g,%.17g,%.17g]", rect[0], rect[1], rect[2], rect[3]);
        screenshot_fields(body, shot);
    } else {
        if (!(nonempty(text) || nonempty(package) || idle))
            bad_request("Provide at least one of --text, --pkg, or --idle.");
        optional_string(body, "text", text);
        optional_string(body, "package", package);
        if (idle) bool_field(body, "idle", true);
    }
    number_field(body, "timeout_sec", timeout);
    return fmax(client_timeout, fmin(30, timeout) + 70);
}

static void batch_command(Args args, Buffer *body, ScreenshotOptions *shot) {
    field(body, "actions");
    append(body, "[");
    int taps = 0;
    bool last_tap = false, capture = false;
    while (args.count) {
        const char *arg = option(&args);
        if (SAME(arg, "--tap") && !capture && taps < 2) {
            if (taps) append(body, ",");
            append(body, "{");
            string_field(body, "type", "tap");
            coordinates(body, take(&args), "norm_x", "norm_y");
            append(body, "}");
            taps++;
            last_tap = true;
        } else if (SAME(arg, "--delay-ms") && !capture && last_tap) {
            append(body, ",{");
            string_field(body, "type", "delay");
            number_field(body, "ms", number(take(&args)));
            append(body, "}");
            last_tap = false;
        } else if (SAME(arg, "--screenshot") && taps && !capture) {
            capture = true;
        } else if (!screenshot_option(&args, shot, arg)) {
            bad_request("Invalid batch sequence. Provide one or two taps followed by --screenshot.");
        }
    }
    if (!capture) bad_request("Batch needs one or two taps followed by --screenshot.");
    append(body, ",{");
    string_field(body, "type", "screenshot");
    screenshot_fields(body, shot);
    append(body, "}]");
}

int main(int argc, char **argv) {
    signal(SIGPIPE, SIG_IGN);
    const char *env = getenv("ANDROID_CTL_URL");
    if (nonempty(env)) base_url = env;
    env = getenv("MASS_SESSION_ID");
    if (env) session_id = env;
    env = getenv("ANDROID_CTL_TIMEOUT");
    const char *timeout_text = nonempty(env) ? env : "75";
    Args args = {argv + 1, argc - 1};
    while (args.count) {
        const char *arg = *args.next;
        if (SAME(arg, "--help") || SAME(arg, "-h")) help();
        if (!(SAME(arg, "--url") || SAME(arg, "--session") || SAME(arg, "--timeout"))) break;
        take(&args);
        const char *value = take(&args);
        if (SAME(arg, "--url")) base_url = value;
        else if (SAME(arg, "--session")) session_id = value;
        else timeout_text = value;
    }
    client_timeout = number(timeout_text);
    if (client_timeout < 0 || client_timeout > 86400) bad_request("Invalid client timeout.");
    if (client_timeout == 0) client_timeout = 86400;

    const char *command = option(&args);
    const char *path = NULL, *method = "POST";
    Buffer body = {0}, route = {0};
    append(&body, "{");
    ScreenshotOptions shot = {0};
    bool image = false, changed = false;
    if (SAME(command, "status")) {
        path = "/status";
        method = "GET";
    } else if (SAME(command, "ui")) {
        bool interactive = true;
        const char *max_nodes = "120";
        while (args.count) {
            const char *arg = option(&args);
            if (SAME(arg, "--all")) interactive = false;
            else if (SAME(arg, "--interactive-only")) interactive = true;
            else if (SAME(arg, "--max-nodes")) max_nodes = take(&args);
            else bad_request("Unexpected ui argument.");
        }
        format(&route, "/ui?interactive_only=%s&max_nodes=%.17g", interactive ? "true" : "false", number(max_nodes));
        path = route.text;
        method = "GET";
    } else if (SAME(command, "screenshot")) {
        while (args.count) {
            if (!screenshot_option(&args, &shot, option(&args))) bad_request("Unexpected screenshot argument.");
        }
        screenshot_fields(&body, &shot);
        path = "/screenshot";
        image = true;
    } else if (SAME(command, "tap") || SAME(command, "long-press") || SAME(command, "input")) {
        tap_or_input(args, &body, command);
        format(&route, "/%s", command);
        path = route.text;
    } else if (SAME(command, "swipe") || SAME(command, "scroll")) {
        swipe_or_scroll(args, &body, SAME(command, "scroll"));
        path = "/swipe";
    } else if (SAME(command, "key")) {
        string_field(&body, "key", option(&args));
        path = "/key";
    } else if (SAME(command, "app")) {
        const char *action = option(&args);
        if (SAME(action, "open")) {
            string_field(&body, "target", option(&args));
            path = "/app/open";
        } else if (SAME(action, "return")) {
            path = "/app/return";
        } else if (SAME(action, "current")) {
            path = "/status";
            method = "GET";
        } else if (SAME(action, "list")) {
            const char *query = "";
            while (args.count) {
                if (!SAME(option(&args), "--query")) bad_request("Unexpected app list argument.");
                query = take(&args);
            }
            append(&route, "/apps");
            if (*query) { append(&route, "?query="); encode_query(&route, query); }
            path = route.text;
            method = "GET";
        } else bad_request("Unexpected app subcommand.");
    } else if (SAME(command, "wait") || SAME(command, "wait-change")) {
        changed = image = SAME(command, "wait-change");
        client_timeout = wait_command(args, &body, changed ? &shot : NULL);
        path = changed ? "/wait-change" : "/wait";
    } else if (SAME(command, "notify")) {
        path = notify_command(args, &body) ? "/notify/cancel" : "/notify";
    } else if (SAME(command, "batch")) {
        batch_command(args, &body, &shot);
        path = "/batch";
        image = true;
    } else bad_request("Unknown command. See android-ctl --help.");

    append(&body, "}");
    Response response = request(method, path, SAME(method, "GET") ? NULL : &body, client_timeout);
    int code = image ? save_screenshot(&response, shot.out, changed) : print_response(&response, "empty_response");
    free(response.header_text);
    free(response.bytes.text);
    free(body.text);
    free(route.text);
    return code;
}
