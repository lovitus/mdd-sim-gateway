#include <arpa/inet.h>
#include <errno.h>
#include <poll.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/socket.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include <libusb.h>

/* Fake libusb harness state (shared across fork when mapped via mmap). */
struct fake_usb_state {
    int sim_events_supported;
    int trickle_mode;
    int fragment_ok_mode;
    int fragment_step;
    unsigned int bulk_in_calls;
    int count_idle_reads;
};

static struct fake_usb_state *fake_usb;

struct libusb_context {
    int dummy;
};
struct libusb_device {
    uint8_t bus;
    uint8_t address;
};
struct libusb_device_handle {
    struct libusb_device *dev;
};

static struct libusb_context fake_ctx;
static struct libusb_device fake_dev = {.bus = 1, .address = 2};
static struct libusb_device_handle fake_handle = {.dev = &fake_dev};

static struct libusb_endpoint_descriptor fake_eps[2] = {
    {.bEndpointAddress = 0x81, .bmAttributes = LIBUSB_TRANSFER_TYPE_BULK},
    {.bEndpointAddress = 0x01, .bmAttributes = LIBUSB_TRANSFER_TYPE_BULK},
};
static struct libusb_interface_descriptor fake_alt = {
    .bInterfaceNumber = 2,
    .bAlternateSetting = 0,
    .bNumEndpoints = 2,
    .bInterfaceClass = LIBUSB_CLASS_VENDOR_SPEC,
    .endpoint = fake_eps,
};
static struct libusb_interface fake_iface = {
    .altsetting = &fake_alt,
    .num_altsetting = 1,
};
static struct libusb_config_descriptor fake_config = {
    .bNumInterfaces = 1,
    .interface = &fake_iface,
};

static char last_at_cmd[128];
static int pending_at_reply;

int LIBUSB_CALL libusb_init(libusb_context **ctx) {
    if (ctx) *ctx = &fake_ctx;
    return LIBUSB_SUCCESS;
}

void LIBUSB_CALL libusb_exit(libusb_context *ctx) { (void)ctx; }

ssize_t LIBUSB_CALL libusb_get_device_list(libusb_context *ctx, libusb_device ***list) {
    (void)ctx;
    libusb_device **arr = calloc(2, sizeof(libusb_device *));
    if (!arr) return LIBUSB_ERROR_NO_MEM;
    arr[0] = &fake_dev;
    *list = arr;
    return 1;
}

void LIBUSB_CALL libusb_free_device_list(libusb_device **list, int unref_devices) {
    (void)unref_devices;
    free(list);
}

int LIBUSB_CALL libusb_get_device_descriptor(libusb_device *dev, struct libusb_device_descriptor *desc) {
    (void)dev;
    memset(desc, 0, sizeof(*desc));
    desc->idVendor = 0x2c7c;
    desc->idProduct = 0x0125;
    return LIBUSB_SUCCESS;
}

int LIBUSB_CALL libusb_get_active_config_descriptor(libusb_device *dev, struct libusb_config_descriptor **config) {
    (void)dev;
    *config = &fake_config;
    return LIBUSB_SUCCESS;
}

void LIBUSB_CALL libusb_free_config_descriptor(struct libusb_config_descriptor *config) { (void)config; }

uint8_t LIBUSB_CALL libusb_get_bus_number(libusb_device *dev) { return dev ? dev->bus : 0; }
uint8_t LIBUSB_CALL libusb_get_device_address(libusb_device *dev) { return dev ? dev->address : 0; }
libusb_device *LIBUSB_CALL libusb_get_device(libusb_device_handle *h) { return h ? h->dev : NULL; }

int LIBUSB_CALL libusb_open(libusb_device *dev, libusb_device_handle **dev_handle) {
    (void)dev;
    *dev_handle = &fake_handle;
    return LIBUSB_SUCCESS;
}

void LIBUSB_CALL libusb_close(libusb_device_handle *dev_handle) { (void)dev_handle; }

int LIBUSB_CALL libusb_get_string_descriptor_ascii(libusb_device_handle *h, uint8_t idx, unsigned char *data, int len) {
    (void)h;
    (void)idx;
    (void)data;
    (void)len;
    return 0;
}

int LIBUSB_CALL libusb_kernel_driver_active(libusb_device_handle *h, int iface) {
    (void)h;
    (void)iface;
    return 0;
}

int LIBUSB_CALL libusb_claim_interface(libusb_device_handle *h, int iface) {
    (void)h;
    (void)iface;
    return LIBUSB_SUCCESS;
}

int LIBUSB_CALL libusb_release_interface(libusb_device_handle *h, int iface) {
    (void)h;
    (void)iface;
    return LIBUSB_SUCCESS;
}

int LIBUSB_CALL libusb_control_transfer(libusb_device_handle *h, uint8_t bmRequestType, uint8_t bRequest,
                                        uint16_t wValue, uint16_t wIndex, unsigned char *data,
                                        uint16_t wLength, unsigned int timeout) {
    (void)h; (void)bmRequestType; (void)bRequest; (void)wValue;
    (void)wIndex; (void)data; (void)wLength; (void)timeout;
    return 0;
}

int LIBUSB_CALL libusb_bulk_transfer(libusb_device_handle *h, unsigned char endpoint,
                                     unsigned char *data, int length, int *transferred,
                                     unsigned int timeout) {
    (void)h;
    if ((endpoint & LIBUSB_ENDPOINT_DIR_MASK) == LIBUSB_ENDPOINT_OUT) {
        size_t n = (size_t)length < sizeof(last_at_cmd) - 1 ? (size_t)length : sizeof(last_at_cmd) - 1;
        memcpy(last_at_cmd, data, n);
        last_at_cmd[n] = '\0';
        pending_at_reply = 1;
        *transferred = length;
        return LIBUSB_SUCCESS;
    }

    if (fake_usb->trickle_mode) {
        usleep(1000);
        if (length > 0) {
            data[0] = 'X';
            *transferred = 1;
        } else {
            *transferred = 0;
        }
        return LIBUSB_SUCCESS;
    }

    if (fake_usb->fragment_ok_mode) {
        usleep(10000);
        fake_usb->fragment_step++;
        if (fake_usb->fragment_step < 5) {
            const char *chunk = "A";
            memcpy(data, chunk, 1);
            *transferred = 1;
        } else {
            const char *ok = "\r\nOK\r\n";
            size_t len = strlen(ok);
            memcpy(data, ok, len);
            *transferred = (int)len;
        }
        return LIBUSB_SUCCESS;
    }

    if (pending_at_reply) {
        pending_at_reply = 0;
        if (strstr(last_at_cmd, "QSIMSTAT") && !fake_usb->sim_events_supported) {
            const char *err = "\r\nERROR\r\n";
            size_t len = strlen(err);
            memcpy(data, err, len);
            *transferred = (int)len;
            return LIBUSB_SUCCESS;
        }
        const char *ok = "\r\nOK\r\n";
        size_t len = strlen(ok);
        memcpy(data, ok, len);
        *transferred = (int)len;
        return LIBUSB_SUCCESS;
    }

    if (fake_usb->count_idle_reads) {
        __sync_fetch_and_add(&fake_usb->bulk_in_calls, 1U);
    }
    if (timeout > 0) {
        usleep(timeout > 10 ? 10000U : timeout * 1000U);
    }
    *transferred = 0;
    return LIBUSB_ERROR_TIMEOUT;
}

#define main mdd_cellular_io_entry
#include "mdd_cellular_io.c"
#undef main

static uint64_t mono_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint64_t)ts.tv_sec * 1000ULL + (uint64_t)ts.tv_nsec / 1000000ULL;
}

static int read_exact(int fd, void *buf, size_t len, int timeout_ms) {
    unsigned char *p = buf;
    size_t got = 0;
    uint64_t deadline = mono_ms() + (uint64_t)timeout_ms;
    while (got < len) {
        int rem = (int)(deadline > mono_ms() ? deadline - mono_ms() : 0);
        if (rem <= 0) return -1;
        struct pollfd pfd = {.fd = fd, .events = POLLIN};
        int prc = poll(&pfd, 1, rem);
        if (prc < 0 && errno == EINTR) continue;
        if (prc <= 0) return -1;
        ssize_t n = read(fd, p + got, len - got);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return -1;
        got += (size_t)n;
    }
    return 0;
}

static int recv_ipc_frame(int fd, uint8_t *type, uint32_t *req_id,
                          unsigned char *payload, size_t cap, uint32_t *length, int timeout_ms) {
    struct mdd_io_header hdr;
    if (read_exact(fd, &hdr, sizeof(hdr), timeout_ms) < 0) return -1;
    uint32_t plen = ntohl(hdr.length_be);
    if (plen > cap) return -1;
    if (plen && read_exact(fd, payload, plen, timeout_ms) < 0) return -1;
    *type = hdr.type;
    *req_id = ntohl(hdr.request_id_be);
    *length = plen;
    return 0;
}

static int send_ipc_frame(int fd, uint8_t type, uint32_t req_id, const void *payload, uint32_t length) {
    struct mdd_io_header hdr = {
        .version = MDD_IO_VERSION,
        .type = type,
        .flags_be = 0,
        .request_id_be = htonl(req_id),
        .length_be = htonl(length),
    };
    if (write(fd, &hdr, sizeof(hdr)) != (ssize_t)sizeof(hdr)) return -1;
    if (length && write(fd, payload, length) != (ssize_t)length) return -1;
    return 0;
}

#define CHECK(expr) do { \
    if (!(expr)) { \
        fprintf(stderr, "%s:%d: check failed: %s\n", __FILE__, __LINE__, #expr); \
        return 1; \
    } \
} while (0)

static int test_raw_exchange_monotonic_deadline(void) {
    memset(&state, 0, sizeof(state));
    state.usb_handle = &fake_handle;
    struct at_channel ch = {.interface_number = 2, .input_endpoint = 0x81, .output_endpoint = 0x01};
    char resp[256];

    /* 1. Rapid non-terminal reads must still wait for real monotonic timeout (~220ms). */
    fake_usb->trickle_mode = 1;
    fake_usb->fragment_ok_mode = 0;
    uint64_t t0 = mono_ms();
    int rc = raw_exchange(&ch, (const unsigned char *)"AT\r", 3, resp, sizeof(resp), 220U);
    uint64_t elapsed = mono_ms() - t0;
    fake_usb->trickle_mode = 0;
    CHECK(rc == -1);
    CHECK(elapsed >= 180ULL && elapsed <= 1500ULL);

    /* 2. Fragmented OK arriving over ~50ms (5 * 10ms) must succeed under 600ms timeout. */
    fake_usb->fragment_ok_mode = 1;
    fake_usb->fragment_step = 0;
    rc = raw_exchange(&ch, (const unsigned char *)"AT\r", 3, resp, sizeof(resp), 600U);
    fake_usb->fragment_ok_mode = 0;
    CHECK(rc == 0);
    CHECK(strstr(resp, "\r\nOK") != NULL);
    return 0;
}

static int test_idle_loop(int sim_events_supported, int use_sigterm) {
    int ipc_fds[2];
    int watch_fds[2];
    CHECK(socketpair(AF_UNIX, SOCK_STREAM, 0, ipc_fds) == 0);
    CHECK(pipe(watch_fds) == 0);

    fake_usb->sim_events_supported = sim_events_supported;
    fake_usb->bulk_in_calls = 0;
    fake_usb->count_idle_reads = 0;

    pid_t pid = fork();
    CHECK(pid >= 0);
    if (pid == 0) {
        close(ipc_fds[0]);
        close(watch_fds[1]);
        char ipc_arg[16], watch_arg[16];
        snprintf(ipc_arg, sizeof(ipc_arg), "%d", ipc_fds[1]);
        snprintf(watch_arg, sizeof(watch_arg), "%d", watch_fds[0]);
        char *argv[] = {
            "mdd-cellular-io",
            "--ipc-fd", ipc_arg,
            "--watch-fd", watch_arg,
            "--vid", "0x2c7c",
            "--pid", "0x0125",
            "--bus", "1",
            "--address", "2",
            NULL
        };
        _exit(mdd_cellular_io_entry(13, argv));
    }

    close(ipc_fds[1]);
    close(watch_fds[0]);

    uint8_t type = 0;
    uint32_t req_id = 0, len = 0;
    unsigned char buf[512];
    CHECK(recv_ipc_frame(ipc_fds[0], &type, &req_id, buf, sizeof(buf), &len, 2000) == 0);
    CHECK(type == MDD_IO_LINK_STATE);

    fake_usb->count_idle_reads = 1;
    usleep(500000);
    fake_usb->count_idle_reads = 0;

    unsigned int idle_reads = fake_usb->bulk_in_calls;
    if (!sim_events_supported) {
        CHECK(idle_reads == 0U);
    } else {
        /* 500ms at <=4 Hz (250ms poll) is at most 3 reads; 50 Hz busy-loop would do ~25+. */
        CHECK(idle_reads <= 4U);
    }

    /* Verify prompt IPC wakeup for isolation check (with VM scheduling headroom). */
    uint64_t t0 = mono_ms();
    CHECK(send_ipc_frame(ipc_fds[0], MDD_IO_ISOLATION_CHECK, 42, NULL, 0) == 0);
    CHECK(recv_ipc_frame(ipc_fds[0], &type, &req_id, buf, sizeof(buf), &len, 1000) == 0);
    uint64_t ipc_ms = mono_ms() - t0;
    CHECK(type == MDD_IO_RESPONSE && req_id == 42 && len >= 4);
    uint32_t status_be = 0;
    memcpy(&status_be, buf, 4);
    CHECK(ntohl(status_be) == 0);
    CHECK(ipc_ms < 500ULL);

    if (use_sigterm) {
        uint64_t s0 = mono_ms();
        CHECK(kill(pid, SIGTERM) == 0);
        int st = 0;
        pid_t waited = 0;
        while ((mono_ms() - s0) < 2000ULL) {
            waited = waitpid(pid, &st, WNOHANG);
            if (waited == pid) break;
            usleep(5000);
        }
        if (waited != pid) {
            kill(pid, SIGKILL);
            waitpid(pid, &st, 0);
            fprintf(stderr, "child did not exit promptly on SIGTERM\n");
            return 1;
        }
        CHECK(WIFEXITED(st) && WEXITSTATUS(st) == 0);
    } else {
        CHECK(send_ipc_frame(ipc_fds[0], MDD_IO_SHUTDOWN, 43, NULL, 0) == 0);
        CHECK(recv_ipc_frame(ipc_fds[0], &type, &req_id, buf, sizeof(buf), &len, 1000) == 0);
        int st = 0;
        CHECK(waitpid(pid, &st, 0) == pid);
        CHECK(WIFEXITED(st) && WEXITSTATUS(st) == 0);
    }

    close(ipc_fds[0]);
    close(watch_fds[1]);
    return 0;
}

int main(void) {
    fake_usb = mmap(NULL, sizeof(*fake_usb), PROT_READ | PROT_WRITE,
                    MAP_SHARED | MAP_ANON, -1, 0);
    CHECK(fake_usb != MAP_FAILED);
    memset(fake_usb, 0, sizeof(*fake_usb));

    if (test_raw_exchange_monotonic_deadline() != 0) return 1;
    if (test_idle_loop(0, 1) != 0) return 1;
    if (test_idle_loop(1, 0) != 0) return 1;

    munmap(fake_usb, sizeof(*fake_usb));
    return 0;
}
