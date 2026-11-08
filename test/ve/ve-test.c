// SPDX-License-Identifier: GPL-2.0-only
/*
 * Test tool for the Allwinner H616 video engine driver (/dev/sun50i-ve).
 *
 *   ve-test info
 *   ve-test decode [-n N] IN.jpg OUT.nv12
 *   ve-test encode [-n N] [-q QP] [-c] [-k GOP] [-r] W H IN.nv12 OUT.h264
 *   ve-test chain [-q QP] [-c] [-k GOP] [-v] OUT.h264 IN.jpg...
 *   ve-test hostile [-n N] IN.jpg
 *
 * decode writes the whole surface image (with padding). encode reads
 * frames of W x H NV12 (no padding) from IN.nv12, in a loop, and writes an
 * Annex B stream. -r makes a second pass at QP + 6 for every P frame and
 * sends the first one, to exercise the pass model. chain -v also does the
 * retry pass and checks that encoding never changes the source surface.
 */

#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <pthread.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include <linux/sun50i-ve.h>

#define DEV "/dev/sun50i-ve"

static const char *argv0 = "ve-test";

static void die(const char *fmt, ...) __attribute__((format(printf, 1, 2), noreturn));

#include <stdarg.h>
static void die(const char *fmt, ...)
{
	va_list ap;

	fprintf(stderr, "%s: ", argv0);
	va_start(ap, fmt);
	vfprintf(stderr, fmt, ap);
	va_end(ap);
	fputc('\n', stderr);
	exit(1);
}

static double now_ms(void)
{
	struct timespec ts;

	clock_gettime(CLOCK_MONOTONIC, &ts);
	return ts.tv_sec * 1e3 + ts.tv_nsec / 1e6;
}

static uint8_t *read_file(const char *path, size_t *len)
{
	struct stat st;
	uint8_t *buf;
	FILE *f;

	f = fopen(path, "rb");
	if (!f || fstat(fileno(f), &st))
		die("%s: %s", path, strerror(errno));
	buf = malloc(st.st_size ? st.st_size : 1);
	if (!buf || fread(buf, 1, st.st_size, f) != (size_t)st.st_size)
		die("%s: read failed", path);
	fclose(f);
	*len = st.st_size;
	return buf;
}

static int jpeg_size(const uint8_t *p, size_t len, unsigned *w, unsigned *h)
{
	size_t i = 2;

	if (len < 4 || p[0] != 0xff || p[1] != 0xd8)
		return -1;
	while (i + 4 <= len) {
		unsigned m, l;

		if (p[i] != 0xff)
			return -1;
		m = p[i + 1];
		if (m == 0xff) {
			i++;
			continue;
		}
		l = p[i + 2] << 8 | p[i + 3];
		if (m >= 0xc0 && m <= 0xc3 && i + 9 <= len) {
			*h = p[i + 5] << 8 | p[i + 6];
			*w = p[i + 7] << 8 | p[i + 8];
			return 0;
		}
		i += 2 + l;
	}
	return -1;
}

static int ve_open(void)
{
	int fd = open(DEV, O_RDWR | O_CLOEXEC);

	if (fd < 0)
		die("%s: %s", DEV, strerror(errno));
	return fd;
}

static void configure(int fd, unsigned w, unsigned h, unsigned flags,
		      unsigned surfaces, struct sun50i_ve_config *c)
{
	memset(c, 0, sizeof(*c));
	c->width = w;
	c->height = h;
	c->flags = flags;
	c->num_surfaces = surfaces;
	if (ioctl(fd, SUN50I_VE_IOC_CONFIGURE, c))
		die("configure %ux%u: %s (status %u)", w, h, strerror(errno),
		    c->status);
}

/* H.264 bit writer for the test streams. */
struct bw {
	uint8_t buf[SUN50I_VE_MAX_UNIT_BYTES];
	unsigned bits;
};

static void put(struct bw *b, uint32_t v, unsigned n)
{
	while (n--) {
		unsigned bit = (v >> n) & 1;

		if (b->bits >= 8 * sizeof(b->buf))
			die("header too long");
		if (bit)
			b->buf[b->bits / 8] |= 0x80 >> (b->bits % 8);
		else
			b->buf[b->bits / 8] &= ~(0x80 >> (b->bits % 8));
		b->bits++;
	}
}

static void ue(struct bw *b, uint32_t v)
{
	unsigned n = 0;

	while ((v + 1) >> (n + 1))
		n++;
	put(b, 0, n);
	put(b, v + 1, n + 1);
}

static void se(struct bw *b, int v)
{
	ue(b, v > 0 ? 2 * v - 1 : -2 * v);
}

static void trailing(struct bw *b)
{
	put(b, 1, 1);
	while (b->bits % 8)
		put(b, 0, 1);
}

struct stream {
	unsigned w, h, mbw, mbh;
	int cabac;
	unsigned frame_num;
	unsigned idr_id;
};

static void sps(struct stream *st, struct bw *b)
{
	unsigned crop_r = (16 * st->mbw - st->w) / 2;
	unsigned crop_b = (16 * st->mbh - st->h) / 2;

	memset(b, 0, sizeof(*b));
	put(b, 0x67, 8);
	put(b, st->cabac ? 77 : 66, 8);
	put(b, st->cabac ? 0x40 : 0xc0, 8);
	put(b, 40, 8);
	ue(b, 0);
	ue(b, 4);	/* log2_max_frame_num_minus4: 8 bits */
	ue(b, 2);	/* pic_order_cnt_type */
	ue(b, 1);	/* max_num_ref_frames */
	put(b, 0, 1);
	ue(b, st->mbw - 1);
	ue(b, st->mbh - 1);
	put(b, 1, 1);	/* frame_mbs_only_flag */
	put(b, 1, 1);	/* direct_8x8_inference_flag */
	if (crop_r || crop_b) {
		put(b, 1, 1);
		ue(b, 0);
		ue(b, crop_r);
		ue(b, 0);
		ue(b, crop_b);
	} else {
		put(b, 0, 1);
	}
	put(b, 0, 1);	/* vui_parameters_present_flag */
	trailing(b);
}

static void pps(struct stream *st, struct bw *b)
{
	memset(b, 0, sizeof(*b));
	put(b, 0x68, 8);
	ue(b, 0);
	ue(b, 0);
	put(b, st->cabac, 1);
	put(b, 0, 1);
	ue(b, 0);	/* num_slice_groups_minus1 */
	ue(b, 0);
	ue(b, 0);
	put(b, 0, 1);
	put(b, 0, 2);
	se(b, 0);	/* pic_init_qp_minus26 */
	se(b, 0);
	se(b, 0);	/* chroma_qp_index_offset */
	put(b, 1, 1);	/* deblocking_filter_control_present_flag */
	put(b, 0, 1);
	put(b, 0, 1);
	trailing(b);
}

static void slice(struct stream *st, struct bw *b, int key, unsigned qp,
		  unsigned cabac_init)
{
	memset(b, 0, sizeof(*b));
	put(b, key ? 0x65 : 0x41, 8);
	ue(b, 0);
	ue(b, key ? 7 : 5);
	ue(b, 0);
	put(b, st->frame_num & 0xff, 8);
	if (key)
		ue(b, st->idr_id & 0xffff);
	if (!key) {
		put(b, 0, 1);	/* num_ref_idx_active_override_flag */
		put(b, 0, 1);	/* ref_pic_list_modification_flag_l0 */
	}
	if (key) {
		put(b, 0, 1);
		put(b, 0, 1);
	} else {
		put(b, 0, 1);	/* adaptive_ref_pic_marking_mode_flag */
	}
	if (st->cabac && !key)
		ue(b, cabac_init);
	se(b, (int)qp - 26);
	ue(b, 0);	/* disable_deblocking_filter_idc */
	se(b, 0);
	se(b, 0);
}

struct enc {
	int fd;
	struct stream st;
	struct sun50i_ve_config cfg;
	uint8_t *out;
	unsigned last_pass;
	uint8_t hdr[SUN50I_VE_MAX_UNITS * SUN50I_VE_MAX_UNIT_BYTES];
};

static int encode_pass(struct enc *e, unsigned surface, int key, unsigned qp,
		       unsigned ref, struct sun50i_ve_encode *r)
{
	struct bw b[3];
	unsigned n = 0, i, off = 0;

	if (key) {
		sps(&e->st, &b[n++]);
		pps(&e->st, &b[n++]);
	}
	slice(&e->st, &b[n++], key, qp, 0);

	memset(r, 0, sizeof(*r));
	for (i = 0; i < n; i++) {
		memcpy(e->hdr + off, b[i].buf, (b[i].bits + 7) / 8);
		off += (b[i].bits + 7) / 8;
		r->unit_bits[i] = b[i].bits;
	}
	r->flags = key ? SUN50I_VE_ENC_KEY : 0;
	r->surface = surface;
	r->reference_pass = ref;
	r->qp = qp;
	r->num_units = n;
	r->headers = (uintptr_t)e->hdr;
	r->stream = (uintptr_t)e->out;
	r->stream_capacity = e->cfg.stream_bytes;

	return ioctl(e->fd, SUN50I_VE_IOC_ENCODE, r);
}

/* Encode one frame, and return the bytes written to f. */
static size_t encode_frame(struct enc *e, unsigned surface, int key,
			   unsigned qp, int retry, FILE *f, double *hw_ms)
{
	struct sun50i_ve_encode r, r2;

	if (key) {
		e->st.frame_num = 0;
		e->st.idr_id++;
	}
	if (encode_pass(e, surface, key, qp, e->last_pass, &r))
		die("encode: %s (status %u, hw %08x)", strerror(errno),
		    r.status, r.hw_status);
	*hw_ms = r.hw_time_ns / 1e6;
	if (retry && !key) {
		uint8_t *keep = malloc(r.bytes_used);

		memcpy(keep, e->out, r.bytes_used);
		if (encode_pass(e, surface, key, qp + 6 > 51 ? 51 : qp + 6, 0,
				&r2))
			die("retry pass: %s (status %u)", strerror(errno),
			    r2.status);
		memcpy(e->out, keep, r.bytes_used);
		free(keep);
	}
	fwrite(e->out, 1, r.bytes_used, f);
	e->last_pass = r.pass_id;
	e->st.frame_num++;
	return r.bytes_used;
}

static void enc_init(struct enc *e, int fd, unsigned w, unsigned h, int cabac,
		     unsigned surfaces)
{
	memset(e, 0, sizeof(*e));
	e->fd = fd;
	e->st.w = w;
	e->st.h = h;
	e->st.mbw = (w + 15) / 16;
	e->st.mbh = (h + 15) / 16;
	e->st.cabac = cabac;
	configure(fd, w, h, SUN50I_VE_CONFIG_ENCODE |
		  (cabac ? SUN50I_VE_CONFIG_CABAC : 0), surfaces, &e->cfg);
	e->out = malloc(e->cfg.stream_bytes);
	if (!e->out)
		die("no memory");
}

static void nv12_to_surface(const struct sun50i_ve_config *c, unsigned w,
			    unsigned h, const uint8_t *src, uint8_t *dst)
{
	unsigned y;

	memset(dst, 0, c->surface_bytes);
	for (y = 0; y < c->luma_rows; y++)
		memcpy(dst + y * c->luma_stride,
		       src + (y < h ? y : h - 1) * w, w);
	for (y = 0; y < c->luma_rows / 2; y++)
		memcpy(dst + c->chroma_offset + y * c->chroma_stride,
		       src + w * h + (y < h / 2 ? y : h / 2 - 1) * w, w);
}

static int cmd_info(void)
{
	struct sun50i_ve_info i;
	int fd = ve_open();

	if (ioctl(fd, SUN50I_VE_IOC_INFO, &i))
		die("info: %s", strerror(errno));
	printf("abi %u caps %#x version %08x id %08x %08x clock %u\n",
	       i.abi_version, i.caps, i.hw_version, i.hw_id[0], i.hw_id[1],
	       i.mod_clock_hz);
	printf("decode %ux%u..%ux%u encode from %ux%u surfaces %u units %u "
	       "x %u bytes jpeg %u sessions %u passes %u\n", i.min_width,
	       i.min_height, i.max_width, i.max_height, i.min_enc_width,
	       i.min_enc_height, i.max_surfaces, i.max_units,
	       i.max_unit_bytes, i.max_jpeg_bytes, i.max_sessions,
	       i.max_passes);
	return 0;
}

static int cmd_decode(int n, const char *in, const char *out)
{
	struct sun50i_ve_config c;
	struct sun50i_ve_decode d;
	struct sun50i_ve_surface_io io;
	double t0, total = 0, hw = 0;
	unsigned w, h;
	uint8_t *jpg, *img;
	size_t len;
	FILE *f;
	int fd, i;

	jpg = read_file(in, &len);
	if (jpeg_size(jpg, len, &w, &h))
		die("%s: no frame header", in);
	fd = ve_open();
	configure(fd, w, h, 0, 1, &c);
	for (i = 0; i < n; i++) {
		memset(&d, 0, sizeof(d));
		d.jpeg = (uintptr_t)jpg;
		d.jpeg_bytes = len;
		t0 = now_ms();
		if (ioctl(fd, SUN50I_VE_IOC_DECODE, &d))
			die("decode: %s (status %u, hw %08x, %ux%u)",
			    strerror(errno), d.status, d.hw_status, d.width,
			    d.height);
		total += now_ms() - t0;
		hw += d.hw_time_ns / 1e6;
	}
	img = malloc(c.surface_bytes);
	memset(&io, 0, sizeof(io));
	io.data = (uintptr_t)img;
	io.bytes = c.surface_bytes;
	if (ioctl(fd, SUN50I_VE_IOC_SURFACE_READ, &io))
		die("surface read: %s", strerror(errno));
	f = fopen(out, "wb");
	if (!f || fwrite(img, 1, c.surface_bytes, f) != c.surface_bytes)
		die("%s: write failed", out);
	fclose(f);
	printf("%ux%u subsampling %u hw_status %08x stride %u rows %u "
	       "chroma_offset %u: %d decodes, ioctl %.3f ms, engine %.3f ms\n",
	       d.width, d.height, d.subsampling, d.hw_status, c.luma_stride,
	       c.luma_rows, c.chroma_offset, n, total / n, hw / n);
	return 0;
}

static int cmd_encode(int n, unsigned qp, int cabac, unsigned gop, int retry,
		      unsigned w, unsigned h, const char *in, const char *out)
{
	struct sun50i_ve_surface_io io;
	struct enc e;
	size_t len, frame = (size_t)w * h * 3 / 2, bytes = 0;
	unsigned frames;
	double t0, total = 0, hw, hwsum = 0;
	uint8_t *src, *img;
	FILE *f;
	int i, fd;

	src = read_file(in, &len);
	frames = len / frame;
	if (!frames)
		die("%s: shorter than one frame", in);
	fd = ve_open();
	enc_init(&e, fd, w, h, cabac, 1);
	img = malloc(e.cfg.surface_bytes);
	f = fopen(out, "wb");
	if (!f)
		die("%s: %s", out, strerror(errno));
	for (i = 0; i < n; i++) {
		nv12_to_surface(&e.cfg, w, h, src + (i % frames) * frame, img);
		memset(&io, 0, sizeof(io));
		io.data = (uintptr_t)img;
		io.bytes = e.cfg.surface_bytes;
		t0 = now_ms();
		if (ioctl(fd, SUN50I_VE_IOC_SURFACE_WRITE, &io))
			die("surface write: %s", strerror(errno));
		bytes += encode_frame(&e, 0, i % gop == 0, qp, retry, f, &hw);
		total += now_ms() - t0;
		hwsum += hw;
	}
	fclose(f);
	printf("%d frames %ux%u qp %u %s: %zu bytes, write+encode %.3f ms, "
	       "engine %.3f ms per frame\n", n, w, h, qp,
	       cabac ? "CABAC" : "CAVLC", bytes, total / n, hwsum / n);
	return 0;
}

static void surface_read(int fd, unsigned surface, uint8_t *img, unsigned bytes)
{
	struct sun50i_ve_surface_io io;

	memset(&io, 0, sizeof(io));
	io.data = (uintptr_t)img;
	io.bytes = bytes;
	io.surface = surface;
	if (ioctl(fd, SUN50I_VE_IOC_SURFACE_READ, &io))
		die("surface read: %s", strerror(errno));
}

static int cmd_chain(unsigned qp, int cabac, unsigned gop, int verify,
		     const char *out, int nin, char **in)
{
	uint8_t *before = NULL, *after = NULL;
	unsigned changed = 0;
	struct sun50i_ve_decode d;
	struct enc e;
	double t0, dec = 0, enc = 0, hw;
	unsigned w, h;
	uint8_t *jpg;
	size_t len, bytes = 0;
	FILE *f;
	int i, fd;

	jpg = read_file(in[0], &len);
	if (jpeg_size(jpg, len, &w, &h))
		die("%s: no frame header", in[0]);
	free(jpg);
	fd = ve_open();
	enc_init(&e, fd, w, h, cabac, 2);
	if (verify) {
		before = malloc(e.cfg.surface_bytes);
		after = malloc(e.cfg.surface_bytes);
	}
	f = fopen(out, "wb");
	if (!f)
		die("%s: %s", out, strerror(errno));
	for (i = 0; i < nin; i++) {
		jpg = read_file(in[i], &len);
		memset(&d, 0, sizeof(d));
		d.jpeg = (uintptr_t)jpg;
		d.jpeg_bytes = len;
		d.surface = i & 1;
		t0 = now_ms();
		if (ioctl(fd, SUN50I_VE_IOC_DECODE, &d))
			die("%s: decode: %s (status %u)", in[i],
			    strerror(errno), d.status);
		dec += now_ms() - t0;
		if (verify)
			surface_read(fd, i & 1, before, e.cfg.surface_bytes);
		t0 = now_ms();
		bytes += encode_frame(&e, i & 1, i % gop == 0, qp, verify, f,
				      &hw);
		enc += now_ms() - t0;
		if (verify) {
			surface_read(fd, i & 1, after, e.cfg.surface_bytes);
			if (memcmp(before, after, e.cfg.surface_bytes))
				changed++;
		}
		free(jpg);
	}
	fclose(f);
	printf("%d frames %ux%u: %zu bytes, decode %.3f ms, encode %.3f ms "
	       "per frame\n", nin, w, h, bytes, dec / nin, enc / nin);
	if (verify)
		printf("verify: surface changed by encode in %u of %d frames\n",
		       changed, nin);
	return 0;
}

/* Hostile client. */

static unsigned checks, failures;

#define EXPECT(cond, ...) do {						\
	checks++;							\
	if (!(cond)) {							\
		failures++;						\
		fprintf(stderr, "FAIL %s:%d: ", __func__, __LINE__);	\
		fprintf(stderr, __VA_ARGS__);				\
		fputc('\n', stderr);					\
	}								\
} while (0)

static int xioctl(int fd, unsigned long cmd, void *arg)
{
	return ioctl(fd, cmd, arg) ? errno : 0;
}

static uint64_t rnd_state = 88172645463325252ULL;

static uint64_t rnd(void)
{
	rnd_state ^= rnd_state << 13;
	rnd_state ^= rnd_state >> 7;
	rnd_state ^= rnd_state << 17;
	return rnd_state;
}

static void good_decode(int fd, const uint8_t *jpg, size_t len, const char *what)
{
	struct sun50i_ve_decode d = { .jpeg = (uintptr_t)jpg,
				      .jpeg_bytes = len };
	int err = xioctl(fd, SUN50I_VE_IOC_DECODE, &d);

	EXPECT(!err, "valid decode after %s: %s status %u hw %08x", what,
	       strerror(err), d.status, d.hw_status);
}

static void on_signal(int sig)
{
	(void)sig;
}

struct worker {
	int fd;
	const uint8_t *jpg;
	size_t len;
	int iters;
	unsigned ok, eintr, other;
	pthread_t thread;
	volatile int done;
};

/* Signals a worker until it is done; the worker is joined only after. */
static void *signal_thread(void *arg)
{
	struct worker *w = arg;

	while (!w->done) {
		pthread_kill(w->thread, SIGUSR1);
		usleep(200);
	}
	return NULL;
}

static void *decode_worker(void *arg)
{
	struct worker *w = arg;
	int i;

	for (i = 0; i < w->iters; i++) {
		struct sun50i_ve_decode d = { .jpeg = (uintptr_t)w->jpg,
					      .jpeg_bytes = w->len };
		int err = xioctl(w->fd, SUN50I_VE_IOC_DECODE, &d);

		if (!err)
			w->ok++;
		else if (err == EINTR)
			w->eintr++;
		else
			w->other++;
	}
	w->done = 1;
	return NULL;
}

static int cmd_hostile(int n, const char *in)
{
	struct sun50i_ve_config c;
	struct sun50i_ve_decode d;
	struct sun50i_ve_encode r;
	struct sun50i_ve_surface_io io;
	struct sigaction sa;
	struct enc e;
	unsigned w, h, i, timeouts = 0, rejected = 0, decoded = 0;
	uint8_t *jpg, *fuzz, *none, *ro;
	size_t len;
	long page = sysconf(_SC_PAGESIZE);
	int fd, fd2, fd3, err;
	double t0;

	jpg = read_file(in, &len);
	if (jpeg_size(jpg, len, &w, &h))
		die("%s: no frame header", in);
	none = mmap(NULL, page, PROT_NONE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
	ro = mmap(NULL, 4 << 20, PROT_READ, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
	if (none == MAP_FAILED || ro == MAP_FAILED)
		die("mmap");

	fd = ve_open();

	/* Before configure. */
	memset(&d, 0, sizeof(d));
	d.jpeg = (uintptr_t)jpg;
	d.jpeg_bytes = len;
	err = xioctl(fd, SUN50I_VE_IOC_DECODE, &d);
	EXPECT(err == EINVAL && d.status == SUN50I_VE_ST_NOT_CONFIGURED,
	       "decode unconfigured: %d %u", err, d.status);
	memset(&r, 0, sizeof(r));
	err = xioctl(fd, SUN50I_VE_IOC_ENCODE, &r);
	EXPECT(err == EINVAL, "encode unconfigured: %d", err);
	EXPECT(xioctl(fd, _IO(SUN50I_VE_IOC_MAGIC, 99), NULL) == ENOTTY,
	       "unknown ioctl");
	EXPECT(xioctl(fd, SUN50I_VE_IOC_INFO, NULL) == EFAULT, "info NULL");
	EXPECT(xioctl(fd, SUN50I_VE_IOC_CONFIGURE, none) == EFAULT,
	       "configure PROT_NONE");

	/* Bad configurations. */
	{
		static const unsigned bad[][4] = {
			{ 0, 0, 0, 1 }, { 1920, 1090, 0, 1 },
			{ 1922, 1080, 0, 1 }, { 641, 480, 0, 1 },
			{ 640, 481, 0, 1 }, { 640, 480, 0, 0 },
			{ 640, 480, 0, 5 }, { 640, 480, 4, 1 },
			{ 640, 480, SUN50I_VE_CONFIG_CABAC, 1 },
			{ 254, 480, SUN50I_VE_CONFIG_ENCODE, 1 },
			{ 640, 62, SUN50I_VE_CONFIG_ENCODE, 1 },
			{ 8, 8, 0, 1 }, { 0xffffffff, 0xffffffff, 0, 1 },
		};

		for (i = 0; i < sizeof(bad) / sizeof(bad[0]); i++) {
			memset(&c, 0, sizeof(c));
			c.width = bad[i][0];
			c.height = bad[i][1];
			c.flags = bad[i][2];
			c.num_surfaces = bad[i][3];
			err = xioctl(fd, SUN50I_VE_IOC_CONFIGURE, &c);
			EXPECT(err == EINVAL &&
			       c.status == SUN50I_VE_ST_INVALID &&
			       !c.surface_bytes,
			       "bad config %u: %d %u", i, err, c.status);
		}
		memset(&c, 0, sizeof(c));
		c.width = w;
		c.height = h;
		c.num_surfaces = 1;
		c.reserved[12] = 1;
		EXPECT(xioctl(fd, SUN50I_VE_IOC_CONFIGURE, &c) == EINVAL,
		       "config reserved");
	}

	enc_init(&e, fd, w, h, 0, 2);

	/* Decode requests out of range. */
	{
		struct sun50i_ve_decode bad[8];

		for (i = 0; i < 8; i++) {
			memset(&bad[i], 0, sizeof(bad[i]));
			bad[i].jpeg = (uintptr_t)jpg;
			bad[i].jpeg_bytes = len;
		}
		bad[0].jpeg_bytes = 0;
		bad[1].jpeg_bytes = (4 << 20) + 1;
		bad[2].surface = 2;
		bad[3].flags = 1;
		bad[4].reserved[7] = 1;
		bad[5].jpeg = 0;
		bad[6].jpeg = (uintptr_t)none;
		bad[7].jpeg = 0xffff000008000000ULL;
		for (i = 0; i < 8; i++) {
			err = xioctl(fd, SUN50I_VE_IOC_DECODE, &bad[i]);
			EXPECT(err == (i >= 5 ? EFAULT : EINVAL),
			       "bad decode %u: %s status %u", i, strerror(err),
			       bad[i].status);
		}
		good_decode(fd, jpg, len, "bad decodes");
	}

	/* Encode requests out of range. */
	{
		struct sun50i_ve_encode ok;

		memset(&ok, 0, sizeof(ok));
		err = encode_pass(&e, 0, 0, 30, 0, &ok);
		EXPECT(err && errno == EINVAL &&
		       ok.status == SUN50I_VE_ST_NO_REFERENCE,
		       "P frame without reference: %d %u", err, ok.status);
		err = encode_pass(&e, 0, 1, 30, 77, &ok);
		EXPECT(err && errno == EINVAL && ok.status == SUN50I_VE_ST_NO_PASS,
		       "unknown pass: %d %u", err, ok.status);
		err = encode_pass(&e, 0, 1, 30, 0, &ok);
		EXPECT(!err && ok.pass_id == 1, "first key frame: %s %u %u",
		       strerror(errno), ok.status, ok.pass_id);
		e.last_pass = ok.pass_id;

		for (i = 0; i < 22; i++) {
			unsigned want = EINVAL;

			encode_pass(&e, 0, 0, 30, e.last_pass, &r);
			memset(&r, 0, sizeof(r));
			{
				struct bw b;

				slice(&e.st, &b, 0, 30, 0);
				memcpy(e.hdr, b.buf, (b.bits + 7) / 8);
				r.unit_bits[0] = b.bits;
			}
			r.qp = 30;
			r.num_units = 1;
			r.headers = (uintptr_t)e.hdr;
			r.stream = (uintptr_t)e.out;
			r.stream_capacity = e.cfg.stream_bytes;
			switch (i) {
			case 0: r.qp = 52; break;
			case 1: r.flags = 4; break;
			case 2: r.surface = 2; break;
			case 3: r.num_units = 0; break;
			case 4: r.num_units = 5; break;
			case 5: r.unit_bits[0] = 7; break;
			case 6: r.unit_bits[0] = 2049; break;
			case 7: r.unit_bits[1] = 8; break;
			case 8: r.cabac_init_idc = 3; break;
			case 9: r.deblocking_filter_idc = 3; break;
			case 10: r.alpha_offset_div2 = 7; break;
			case 11: r.beta_offset_div2 = -7; break;
			case 12: r.stream_capacity = e.cfg.stream_bytes - 1; break;
			case 13: r.reserved[0] = 1; break;
			case 14: e.hdr[0] = 0x67; break;
			case 15: e.hdr[0] = 0xc1; break;
			case 16: e.hdr[0] = 0x45; break;
			case 17: r.headers = 0; want = EFAULT; break;
			case 18: r.headers = (uintptr_t)none; want = EFAULT; break;
			case 19: r.stream = (uintptr_t)ro; want = EFAULT; break;
			case 20: r.stream = 0xffff000008000000ULL; want = EFAULT; break;
			case 21: r.reserved1 = 1; break;
			}
			err = xioctl(fd, SUN50I_VE_IOC_ENCODE, &r);
			EXPECT(err == (int)want && !r.pass_id,
			       "bad encode %u: %s status %u", i, strerror(err),
			       r.status);
		}
	}

	/* Surface I/O. */
	memset(&io, 0, sizeof(io));
	io.data = (uintptr_t)ro;
	io.bytes = e.cfg.surface_bytes;
	EXPECT(xioctl(fd, SUN50I_VE_IOC_SURFACE_READ, &io) == EFAULT,
	       "surface read into read-only memory");
	io.bytes--;
	EXPECT(xioctl(fd, SUN50I_VE_IOC_SURFACE_WRITE, &io) == EINVAL,
	       "surface write short");
	io.bytes++;
	io.data = (uintptr_t)none;
	EXPECT(xioctl(fd, SUN50I_VE_IOC_SURFACE_WRITE, &io) == EFAULT,
	       "surface write from PROT_NONE");

	/* Sessions. */
	fd2 = open(DEV, O_RDWR);
	EXPECT(fd2 >= 0, "second session: %s", strerror(errno));
	fd3 = open(DEV, O_RDWR);
	EXPECT(fd3 < 0 && errno == EBUSY, "third session: %d", fd3);
	if (fd3 >= 0)
		close(fd3);
	if (fd2 >= 0)
		close(fd2);

	/* Fuzzed JPEG frames. */
	fuzz = malloc(len);
	t0 = now_ms();
	for (i = 0; i < (unsigned)n; i++) {
		unsigned k, m = 1 + rnd() % 16;
		size_t flen = len;

		memcpy(fuzz, jpg, len);
		switch (rnd() % 4) {
		case 0:
			for (k = 0; k < m; k++)
				fuzz[rnd() % len] = rnd();
			break;
		case 1:
			for (k = 0; k < m; k++)
				fuzz[rnd() % 1024 % len] = rnd();
			break;
		case 2:
			flen = 4 + rnd() % (len - 4);
			break;
		case 3:
			for (k = 0; k < len; k++)
				fuzz[k] = rnd();
			fuzz[0] = 0xff;
			fuzz[1] = 0xd8;
			break;
		}
		memset(&d, 0, sizeof(d));
		d.jpeg = (uintptr_t)fuzz;
		d.jpeg_bytes = flen;
		d.surface = rnd() % 2;
		err = xioctl(fd, SUN50I_VE_IOC_DECODE, &d);
		if (!err)
			decoded++;
		else if (err == ETIMEDOUT)
			timeouts++;
		else
			rejected++;
		EXPECT(!err || err == EBADMSG || err == EOPNOTSUPP ||
		       err == ERANGE || err == EIO || err == ETIMEDOUT,
		       "fuzz %u: unexpected %s status %u", i, strerror(err),
		       d.status);
		if (i % 64 == 63)
			good_decode(fd, jpg, len, "fuzz");
	}
	printf("fuzz: %d frames in %.0f ms: %u decoded, %u rejected, %u "
	       "timeouts\n", n, now_ms() - t0, decoded, rejected, timeouts);
	good_decode(fd, jpg, len, "fuzz");

	/* Signals while decoding, two threads on one session. */
	memset(&sa, 0, sizeof(sa));
	sa.sa_handler = on_signal;
	sigaction(SIGUSR1, &sa, NULL);
	{
		struct worker wk[2] = {
			{ .fd = fd, .jpg = jpg, .len = len, .iters = 300 },
			{ .fd = fd, .jpg = jpg, .len = len, .iters = 300 },
		};
		pthread_t s[2];

		for (i = 0; i < 2; i++)
			pthread_create(&wk[i].thread, NULL, decode_worker, &wk[i]);
		for (i = 0; i < 2; i++)
			pthread_create(&s[i], NULL, signal_thread, &wk[i]);
		for (i = 0; i < 2; i++)
			pthread_join(s[i], NULL);
		for (i = 0; i < 2; i++)
			pthread_join(wk[i].thread, NULL);
		printf("signals: %u ok, %u EINTR, %u other\n",
		       wk[0].ok + wk[1].ok, wk[0].eintr + wk[1].eintr,
		       wk[0].other + wk[1].other);
		EXPECT(!wk[0].other && !wk[1].other, "signals: other errors");
	}
	good_decode(fd, jpg, len, "signals");

	/* Close in the middle of a request from another thread. */
	for (i = 0; i < 20; i++) {
		pid_t pid = fork();

		if (!pid) {
			int cfd = ve_open();
			struct sun50i_ve_config cc;

			configure(cfd, w, h, 0, 1, &cc);
			for (;;) {
				struct sun50i_ve_decode dd = {
					.jpeg = (uintptr_t)jpg,
					.jpeg_bytes = len };

				ioctl(cfd, SUN50I_VE_IOC_DECODE, &dd);
			}
		}
		usleep(5000 + rnd() % 20000);
		kill(pid, SIGKILL);
		waitpid(pid, NULL, 0);
	}
	good_decode(fd, jpg, len, "killed clients");

	/* Many configurations. */
	for (i = 0; i < 200; i++) {
		configure(fd, w, h, SUN50I_VE_CONFIG_ENCODE, 1 + i % 4, &c);
	}
	configure(fd, w, h, 0, 1, &c);
	good_decode(fd, jpg, len, "reconfigure");

	close(fd);
	printf("hostile: %u checks, %u failures\n", checks, failures);
	return failures ? 1 : 0;
}

static void usage(void)
{
	fprintf(stderr,
		"usage: ve-test info\n"
		"       ve-test decode [-n N] IN.jpg OUT.nv12\n"
		"       ve-test encode [-n N] [-q QP] [-c] [-k GOP] [-r] W H IN.nv12 OUT.h264\n"
		"       ve-test chain [-q QP] [-c] [-k GOP] [-v] OUT.h264 IN.jpg...\n"
		"       ve-test hostile [-n N] IN.jpg\n");
	exit(2);
}

int main(int argc, char **argv)
{
	unsigned qp = 30, gop = 60;
	int n = 1, cabac = 0, retry = 0, verify = 0, opt;
	const char *cmd;

	if (argc < 2)
		usage();
	cmd = argv[1];
	argv++;
	argc--;
	while ((opt = getopt(argc, argv, "n:q:ck:rv")) != -1) {
		switch (opt) {
		case 'n': n = atoi(optarg); break;
		case 'q': qp = atoi(optarg); break;
		case 'c': cabac = 1; break;
		case 'k': gop = atoi(optarg); break;
		case 'r': retry = 1; break;
		case 'v': verify = 1; break;
		default: usage();
		}
	}
	argc -= optind;
	argv += optind;
	if (n < 1 || !gop)
		usage();

	if (!strcmp(cmd, "info") && argc == 0)
		return cmd_info();
	if (!strcmp(cmd, "decode") && argc == 2)
		return cmd_decode(n, argv[0], argv[1]);
	if (!strcmp(cmd, "encode") && argc == 4)
		return cmd_encode(n, qp, cabac, gop, retry, atoi(argv[0]),
				  atoi(argv[1]), argv[2], argv[3]);
	if (!strcmp(cmd, "chain") && argc >= 2)
		return cmd_chain(qp, cabac, gop, verify, argv[0], argc - 1,
				 argv + 1);
	if (!strcmp(cmd, "hostile") && argc == 1)
		return cmd_hostile(n, argv[0]);
	usage();
}
