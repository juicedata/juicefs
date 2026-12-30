//go:build qat

/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/* QAT (qatlib) LZ4 *block* compression and decompression, format-compatible
 * with liblz4 LZ4_compress_default / LZ4_decompress_safe.
 *
 * Hardware LZ4 output is a sequence of "[u32 size][block]" entries (the LZ4
 * frame block layout, without frame header / end mark). The hardware cuts the
 * input into independent blocks (64 KiB, or ~1.8 KiB for incompressible data)
 * whatever lz4BlockMaxSize says, so merge_blocks() rewrites them into one raw
 * LZ4 block. Decompression only re-adds the 4-byte size word.
 *
 * Data is copied through per-instance DMA buffers (qatlib usdm); each call
 * takes one free instance, submits, and polls that instance until done.
 */
#include <dlfcn.h>
#include <errno.h>
#include <glob.h>
#include <limits.h>
#include <pthread.h>
#include <sched.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

#include <qat/cpa.h>
#include <qat/cpa_dc.h>
#include <qat/icp_sal_poll.h>
#include <qat/icp_sal_user.h>
#include <qat/qae_mem.h>

#include "qat_lz4.h"

/* qatlib 24.02 (Ubuntu 24.04) exports these without declaring them in qae_mem.h. */
int32_t qaeMemInit(void);
void qaeMemDestroy(void);

/* qatlib is dlopen()ed, so the binary also runs on hosts without it. */
#define QAT_FUNCS(X)                                                                           \
    X(qaeMemInit) X(qaeMemAllocNUMA) X(qaeVirtToPhysNUMA) X(icp_sal_userStartMultiProcess)     \
    X(icp_sal_DcPollInstance) X(cpaDcGetNumInstances) X(cpaDcGetInstances)                      \
    X(cpaDcInstanceGetInfo2) X(cpaDcSetAddressTranslation) X(cpaDcStartInstance)                \
    X(cpaDcBufferListGetMetaSize) X(cpaDcGetSessionSize) X(cpaDcInitSession)                    \
    X(cpaDcCompressData2) X(cpaDcDecompressData2) X(qaeMemFreeNUMA) X(qaeMemDestroy)            \
    X(icp_sal_userStop) X(cpaDcStopInstance) X(cpaDcRemoveSession)
#define QAT_PTR(f) static __typeof__(&f) p_##f;
QAT_FUNCS(QAT_PTR)
#define qaeMemInit                    (*p_qaeMemInit)
#define qaeMemAllocNUMA               (*p_qaeMemAllocNUMA)
#define qaeVirtToPhysNUMA             (*p_qaeVirtToPhysNUMA)
#define icp_sal_userStartMultiProcess (*p_icp_sal_userStartMultiProcess)
#define icp_sal_DcPollInstance        (*p_icp_sal_DcPollInstance)
#define cpaDcGetNumInstances          (*p_cpaDcGetNumInstances)
#define cpaDcGetInstances             (*p_cpaDcGetInstances)
#define cpaDcInstanceGetInfo2         (*p_cpaDcInstanceGetInfo2)
#define cpaDcSetAddressTranslation    (*p_cpaDcSetAddressTranslation)
#define cpaDcStartInstance            (*p_cpaDcStartInstance)
#define cpaDcBufferListGetMetaSize    (*p_cpaDcBufferListGetMetaSize)
#define cpaDcGetSessionSize           (*p_cpaDcGetSessionSize)
#define cpaDcInitSession              (*p_cpaDcInitSession)
#define cpaDcCompressData2            (*p_cpaDcCompressData2)
#define cpaDcDecompressData2          (*p_cpaDcDecompressData2)
#define qaeMemFreeNUMA                (*p_qaeMemFreeNUMA)
#define qaeMemDestroy                 (*p_qaeMemDestroy)
#define icp_sal_userStop              (*p_icp_sal_userStop)
#define cpaDcStopInstance             (*p_cpaDcStopInstance)
#define cpaDcRemoveSession            (*p_cpaDcRemoveSession)

static void *open_lib(const char *versioned, const char *plain)
{
    void *h = dlopen(versioned, RTLD_NOW | RTLD_GLOBAL);
    return h ? h : dlopen(plain, RTLD_NOW | RTLD_GLOBAL);
}

static int load_qatlib(void)
{
    void *usdm = open_lib("libusdm.so.0", "libusdm.so");
    void *qat = usdm ? open_lib("libqat.so.4", "libqat.so") : NULL;
    if (!qat)
        return -1;
#define QAT_SYM(f)                                                     \
    if (!(p_##f = (__typeof__(p_##f))dlsym(qat, #f)) &&               \
        !(p_##f = (__typeof__(p_##f))dlsym(usdm, #f)))                \
        return -1;
    QAT_FUNCS(QAT_SYM)
    return 0;
}

#define QLZ4_MAX_INST 64
/* Concurrent requests per PF that pay off; the rest go to software. */
#define QLZ4_COMP_PER_PF   4
#define QLZ4_DECOMP_PER_PF 2
#define STORED_FLAG   0x80000000u

/* Largest request; bigger blocks are compressed in pieces of this size. */
#define QLZ4_MAX_IN   (1u << 20)
#define QLZ4_BUF_SZ   (QLZ4_MAX_IN + QLZ4_MAX_IN / 255 + 64)

struct qinst {
    pthread_mutex_t lock;
    CpaInstanceHandle h;
    CpaDcSessionHandle sess;
    CpaBufferList *src, *dst;
    CpaDcRqResults res;
    CpaStatus cb_status;
    volatile int done;
    int node;
    int decomp; /* index into g_pool */
    int dead; /* retired; buffers never reused */
    int errs; /* consecutive failures */
};

static struct qinst g_inst[QLZ4_MAX_INST];
static int g_ninst;
/* Instances are dedicated to compression (g_pool[0]) or decompression (g_pool[1]). */
static struct pool {
    struct qinst *q[QLZ4_MAX_INST];
    int n, live;
    unsigned rr;
} g_pool[2];
#define POLL_SLEEP_NS 2000
#define TIMEOUT_NS    1000000000ull
static struct qlz4_stats g_stats;

static void dc_cb(void *tag, CpaStatus status)
{
    struct qinst *qi = tag;
    qi->cb_status = status;
    __atomic_store_n(&qi->done, 1, __ATOMIC_RELEASE);
}

static void log_err(int decomp, const char *what, int code)
{
    static int n;
    if (__atomic_fetch_add(&n, 1, __ATOMIC_RELAXED) < 5)
        fprintf(stderr, "qat_lz4: %s %s failed: %d\n", decomp ? "decompress" : "compress", what, code);
}

static void free_bl(CpaBufferList *bl)
{
    if (!bl)
        return;
    if (bl->pPrivateMetaData)
        qaeMemFreeNUMA(&bl->pPrivateMetaData);
    if (bl->pBuffers[0].pData)
        qaeMemFreeNUMA((void **)&bl->pBuffers[0].pData);
    qaeMemFreeNUMA((void **)&bl);
}

static CpaBufferList *alloc_bl(CpaInstanceHandle h, int node, Cpa32U size)
{
    Cpa32U meta = 0;
    if (cpaDcBufferListGetMetaSize(h, 1, &meta) != CPA_STATUS_SUCCESS)
        return NULL;
    CpaBufferList *bl = qaeMemAllocNUMA(sizeof(*bl) + sizeof(CpaFlatBuffer), node, 64);
    if (!bl)
        return NULL;
    bl->numBuffers = 1;
    bl->pBuffers = (CpaFlatBuffer *)(bl + 1);
    bl->pPrivateMetaData = meta ? qaeMemAllocNUMA(meta, node, 64) : NULL;
    bl->pBuffers[0].pData = qaeMemAllocNUMA(size, node, 64);
    bl->pBuffers[0].dataLenInBytes = size;
    if (!bl->pBuffers[0].pData || (meta && !bl->pPrivateMetaData)) {
        free_bl(bl);
        return NULL;
    }
    return bl;
}

static CpaDcSessionHandle make_session(struct qinst *qi, int level)
{
    CpaDcSessionSetupData sd;
    Cpa32U sess_sz = 0, ctx_sz = 0;
    memset(&sd, 0, sizeof(sd));
    sd.compLevel = level;
    sd.compType = CPA_DC_LZ4;
    sd.huffType = CPA_DC_HT_STATIC;
    sd.autoSelectBestHuffmanTree = CPA_DC_ASB_DISABLED;
    sd.sessDirection = qi->decomp ? CPA_DC_DIR_DECOMPRESS : CPA_DC_DIR_COMPRESS;
    sd.sessState = CPA_DC_STATELESS;
    sd.checksum = CPA_DC_XXHASH32;
    sd.lz4BlockMaxSize = CPA_DC_LZ4_MAX_BLOCK_SIZE_4M;
    sd.lz4BlockChecksum = CPA_FALSE;
    sd.lz4BlockIndependence = CPA_TRUE;
    sd.minMatch = CPA_DC_MIN_4_BYTE_MATCH;
    if (cpaDcGetSessionSize(qi->h, &sd, &sess_sz, &ctx_sz) != CPA_STATUS_SUCCESS)
        return NULL;
    CpaDcSessionHandle s = qaeMemAllocNUMA(sess_sz, qi->node, 64);
    if (s && cpaDcInitSession(qi->h, s, &sd, NULL, dc_cb) != CPA_STATUS_SUCCESS)
        qaeMemFreeNUMA(&s);
    return s;
}

/* Undo a partly set up instance; never used on retired ones, whose buffers the device may still write. */
static void release_inst(struct qinst *qi)
{
    if (qi->sess) {
        cpaDcRemoveSession(qi->h, qi->sess);
        qaeMemFreeNUMA(&qi->sess);
    }
    free_bl(qi->src);
    free_bl(qi->dst);
    cpaDcStopInstance(qi->h);
}

/* PF owning the device at bus:dev.fn as domain<<16|bdf, or -1 if unknown (e.g. a VF in a VM). */
static long pf_of(Cpa16U bdf)
{
    char pat[64], path[PATH_MAX], link[PATH_MAX];
    const char *name = NULL;
    unsigned dom, bus, dev, fn;
    long pf = -1;
    glob_t g;

    snprintf(pat, sizeof(pat), "/sys/bus/pci/devices/*:%02x:%02x.%x", bdf >> 8, (bdf >> 3) & 0x1f, bdf & 7);
    if (glob(pat, 0, NULL, &g) != 0)
        return -1;
    if (g.gl_pathc == 1) {
        snprintf(path, sizeof(path), "%s/physfn", g.gl_pathv[0]);
        ssize_t k = readlink(path, link, sizeof(link) - 1);
        if (k > 0) {
            link[k] = 0;
            name = strrchr(link, '/') ? strrchr(link, '/') + 1 : link;
        } else {
            snprintf(path, sizeof(path), "%s/sriov_totalvfs", g.gl_pathv[0]);
            if (access(path, F_OK) == 0) /* the device is a PF itself */
                name = strrchr(g.gl_pathv[0], '/') + 1;
        }
        if (name && sscanf(name, "%x:%x:%x.%x", &dom, &bus, &dev, &fn) == 4)
            pf = (long)dom << 16 | bus << 8 | dev << 3 | fn;
    }
    globfree(&g);
    return pf;
}

int qlz4_init(int level, int want_decomp)
{
    Cpa16U n = 0;

    if (g_ninst)
        return g_pool[0].n;
    if (load_qatlib() != 0)
        return -6;
    if (qaeMemInit() != CPA_STATUS_SUCCESS)
        return -1;
    if (icp_sal_userStartMultiProcess("SSL", CPA_FALSE) != CPA_STATUS_SUCCESS) {
        qaeMemDestroy();
        return -2;
    }
    int err = 0;
    /* Enumerate every instance: qatlib lists them device by device, and the per-PF/VF
     * limits below must see all devices before the pool cap applies. */
    struct cand { CpaInstanceHandle h; long pf, vf; int node; signed char role; } *c = NULL;
    CpaInstanceHandle *hs = NULL;
    if (cpaDcGetNumInstances(&n) != CPA_STATUS_SUCCESS || n == 0)
        err = -3;
    else if (!(hs = calloc(n, sizeof(*hs))) || !(c = calloc(n, sizeof(*c))) ||
             cpaDcGetInstances(n, hs) != CPA_STATUS_SUCCESS)
        err = -4;
    if (err) {
        free(hs);
        free(c);
        icp_sal_userStop();
        qaeMemDestroy();
        return err;
    }
    int nvf = 0, by_pf = 1;
    for (int i = 0; i < n; i++) {
        CpaInstanceInfo2 info;
        c[i].h = hs[i];
        c[i].vf = -1;
        c[i].role = -1;
        if (cpaDcInstanceGetInfo2(hs[i], &info) != CPA_STATUS_SUCCESS)
            continue;
        c[i].node = info.nodeAffinity;
        c[i].vf = info.physInstId.packageId;
        c[i].pf = pf_of(info.physInstId.busAddress);
        by_pf &= c[i].pf >= 0;
        int j = 0;
        while (j < i && c[j].vf != c[i].vf)
            j++;
        nvf += j == i;
    }
    free(hs);
    /* Per PF; if PFs cannot be identified (VM), per VF: fewer compressors the more VFs, one decompressor. */
    int cap[2] = {by_pf ? QLZ4_COMP_PER_PF : nvf < 3 ? 4 : nvf <= 5 ? 2 : 1,
                  want_decomp ? (by_pf ? QLZ4_DECOMP_PER_PF : 1) : 0};
    for (int i = 0; i < n && g_ninst < QLZ4_MAX_INST; i++) {
        struct qinst *qi = &g_inst[g_ninst];
        int used[2] = {0, 0}, d;
        if (c[i].vf < 0)
            continue;
        for (int j = 0; j < i; j++)
            if (c[j].role >= 0 && (by_pf ? c[j].pf == c[i].pf : c[j].vf == c[i].vf))
                used[c[j].role]++;
        /* one compressor first, then a decompressor, so small PFs/VFs get both when they can */
        if (used[0] == 0)
            d = 0;
        else if (used[1] < cap[1])
            d = 1;
        else if (used[0] < cap[0])
            d = 0;
        else
            continue;
        memset(qi, 0, sizeof(*qi));
        qi->h = c[i].h;
        qi->node = c[i].node;
        qi->decomp = d;
        if (cpaDcSetAddressTranslation(qi->h, (CpaVirtualToPhysical)qaeVirtToPhysNUMA) != CPA_STATUS_SUCCESS ||
            cpaDcStartInstance(qi->h, 0, NULL) != CPA_STATUS_SUCCESS)
            continue;
        qi->sess = make_session(qi, level);
        if (!qi->sess && d == 1 && used[0] < cap[0]) {
            qi->decomp = d = 0;
            qi->sess = make_session(qi, level);
        }
        qi->src = alloc_bl(qi->h, qi->node, QLZ4_BUF_SZ);
        qi->dst = alloc_bl(qi->h, qi->node, QLZ4_BUF_SZ);
        if (!qi->sess || !qi->src || !qi->dst) {
            release_inst(qi);
            continue;
        }
        pthread_mutex_init(&qi->lock, NULL);
        c[i].role = d;
        g_pool[d].q[g_pool[d].n++] = qi;
        g_ninst++;
    }
    free(c);
    g_pool[0].live = g_pool[0].n;
    g_pool[1].live = g_pool[1].n;
    if (!g_pool[0].n) {
        icp_sal_userStop();
        qaeMemDestroy();
        return -5;
    }
    return g_pool[0].n;
}

static inline int lit_ext(int n)
{
    return n < 15 ? 0 : (n - 15) / 255 + 1;
}

/* Literal-length / match-length extension bytes: 255 255 ... rest. */
static inline int read_len(const uint8_t **p, const uint8_t *end, int base)
{
    int len = base;
    if (base == 15) {
        uint8_t b;
        do {
            if (*p >= end)
                return -1;
            b = *(*p)++;
            len += b;
        } while (b == 255);
    }
    return len;
}

static inline uint8_t *write_lit_len(uint8_t *o, int len)
{
    for (len -= 15; len >= 255; len -= 255)
        *o++ = 255;
    *o++ = len;
    return o;
}

/* Incompressible input comes back as ~1.8 KiB all-literal blocks (585 per MiB). */
#define MAX_SEGS 1024
struct seg { const uint8_t *p; int len; };

/* Emit one sequence whose literals are carry[] + (lit, lit_len); `tail` is the
 * offset + match-length bytes copied verbatim, and `mnib` the match nibble. */
static uint8_t *emit(uint8_t *o, struct seg *carry, int *ncarry, int carry_len, const uint8_t *lit,
                     int lit_len, int mnib, const uint8_t *tail, int tail_len)
{
    int total = carry_len + lit_len;
    *o++ = (total >= 15 ? 15 << 4 : total << 4) | mnib;
    if (total >= 15)
        o = write_lit_len(o, total);
    for (int i = 0; i < *ncarry; i++) {
        memcpy(o, carry[i].p, carry[i].len);
        o += carry[i].len;
    }
    *ncarry = 0;
    if (lit_len)
        memcpy(o, lit, lit_len);
    o += lit_len;
    if (tail_len)
        memcpy(o, tail, tail_len);
    return o + tail_len;
}

/* Hardware output "[u32 size][block]..." -> one raw LZ4 block, built across one
 * or more requests. Every hardware block is independent and ends with a
 * literals-only sequence (stored blocks are all literals); that trailing run is
 * carried and merged into the next block's first sequence, so match offsets
 * stay valid. */
struct merger {
    uint8_t *out, *o, *oend;
    struct seg carry[MAX_SEGS];
    int ncarry, carry_len;
    int in_len; /* input consumed so far */
};

static void merge_init(struct merger *m, uint8_t *out, int out_cap)
{
    m->out = m->o = out;
    m->oend = out + out_cap;
    m->ncarry = m->carry_len = m->in_len = 0;
}

static int merge_blocks(struct merger *m, const uint8_t *in, int in_len)
{
    struct seg *carry = m->carry;
    int off = 0;
    uint8_t *o = m->o;
    const uint8_t *oend = m->oend;

    while (off + 4 <= in_len) {
        uint32_t w;
        memcpy(&w, in + off, 4);
        int blen = w & ~STORED_FLAG;
        if (blen > in_len - off - 4)
            return -1;
        const uint8_t *p = in + off + 4, *end = p + blen;
        off += 4 + blen;
        if (blen == 0)
            continue;
        if (m->ncarry >= MAX_SEGS)
            return -1;
        if (w & STORED_FLAG) {
            carry[m->ncarry++] = (struct seg){p, blen};
            m->carry_len += blen;
            continue;
        }
        int first = 1;
        const uint8_t *run_start = p; /* sequences still to be copied verbatim */
        while (p < end) {
            const uint8_t *s = p;
            uint8_t tok = *p++;
            int lit = read_len(&p, end, tok >> 4);
            if (lit < 0 || lit > end - p)
                return -1;
            const uint8_t *lp = p;
            p += lit;
            if (p == end) { /* last sequence: literals only */
                if (m->ncarry >= MAX_SEGS || oend - o < s - run_start)
                    return -1;
                memcpy(o, run_start, s - run_start);
                o += s - run_start;
                carry[m->ncarry++] = (struct seg){lp, lit};
                m->carry_len += lit;
                break;
            }
            const uint8_t *tail = p;
            if (end - p < 2)
                return -1;
            p += 2;
            if (read_len(&p, end, tok & 15) < 0)
                return -1;
            if (first && m->ncarry) {
                int total = m->carry_len + lit;
                if (oend - o < 1 + lit_ext(total) + total + (p - tail))
                    return -1;
                o = emit(o, carry, &m->ncarry, m->carry_len, lp, lit, tok & 15, tail, p - tail);
                m->carry_len = 0;
                run_start = p;
            }
            first = 0;
        }
    }
    m->o = o;
    return 0;
}

/* The carried literals are always the last carry_len bytes consumed, so after a
 * request they can point at the caller's input instead of the DMA buffer. */
static int merge_add(struct merger *m, const uint8_t *in_end, const uint8_t *hw, int hw_len)
{
    if (hw && merge_blocks(m, hw, hw_len) < 0)
        return -1;
    if (!hw)
        m->carry_len += hw_len;
    if (m->carry_len > m->in_len)
        return -1;
    m->ncarry = m->carry_len > 0;
    if (m->ncarry)
        m->carry[0] = (struct seg){in_end - m->carry_len, m->carry_len};
    return 0;
}

static int merge_finish(struct merger *m)
{
    if (m->oend - m->o < 1 + lit_ext(m->carry_len) + m->carry_len)
        return -1;
    /* final literals-only sequence */
    return emit(m->o, m->carry, &m->ncarry, m->carry_len, NULL, 0, 0, NULL, 0) - m->out;
}

/* One literals-only sequence: what LZ4_compress_default emits for incompressible input. */
static int store_literals(const uint8_t *src, int n, uint8_t *out, int out_cap)
{
    if (1 + lit_ext(n) + n > out_cap)
        return -1;
    uint8_t *o = out;
    *o++ = (n >= 15 ? 15 : n) << 4;
    if (n >= 15)
        o = write_lit_len(o, n);
    memcpy(o, src, n);
    return o + n - out;
}

/* A free live instance (lock held), or NULL if all are busy or retired: callers
 * then use software rather than queue behind QAT. */
static struct qinst *get_inst(struct pool *p)
{
    unsigned start = __atomic_fetch_add(&p->rr, 1, __ATOMIC_RELAXED);
    for (int i = 0; i < p->n; i++) {
        struct qinst *qi = p->q[(start + i) % p->n];
        if (__atomic_load_n(&qi->dead, __ATOMIC_ACQUIRE))
            continue;
        if (pthread_mutex_trylock(&qi->lock) == 0) {
            if (!qi->dead)
                return qi;
            pthread_mutex_unlock(&qi->lock);
        }
    }
    return NULL;
}

static uint64_t now_ns(void)
{
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return (uint64_t)t.tv_sec * 1000000000ull + t.tv_nsec;
}

/* The request may still complete later and DMA into the buffers, so they are
 * never used (or freed) again. */
static void retire(struct qinst *qi, const char *why)
{
    __atomic_store_n(&qi->dead, 1, __ATOMIC_RELEASE);
    int left = __atomic_sub_fetch(&g_pool[qi->decomp].live, 1, __ATOMIC_RELAXED);
    fprintf(stderr, "qat_lz4: instance %d retired (%s), %d left\n", (int)(qi - g_inst), why, left);
}

static void failed(struct qinst *qi)
{
    if (++qi->errs >= 16)
        retire(qi, "16 consecutive errors");
}

/* Device faults, as opposed to input QAT cannot handle; -27 is CPA_DC_ACCEL_PARITY_ERR, missing from older qatlib headers. */
static int hw_fault(CpaDcReqStatus s)
{
    return s == CPA_DC_FATALERR || s == CPA_DC_MAX_RESUBITERR || s == CPA_DC_WDOG_TIMER_ERR || s == CPA_DC_EP_HARDWARE_ERR ||
           (int)s == -27;
}

/* Submit on qi (lock held) and poll until the callback fires or the timeout. */
static int run(struct qinst *qi, Cpa32U in_len)
{
    CpaDcOpData op;
    CpaStatus st;
    uint64_t deadline = now_ns() + TIMEOUT_NS;
    memset(&op, 0, sizeof(op));
    op.flushFlag = CPA_DC_FLUSH_FINAL;
    op.compressAndVerify = qi->decomp ? CPA_FALSE : CPA_TRUE;
    qi->src->pBuffers[0].dataLenInBytes = in_len;
    qi->dst->pBuffers[0].dataLenInBytes = QLZ4_BUF_SZ;
    memset(&qi->res, 0, sizeof(qi->res));
    qi->cb_status = CPA_STATUS_FAIL;
    qi->done = 0;
    do {
        st = qi->decomp ? cpaDcDecompressData2(qi->h, qi->sess, qi->src, qi->dst, &op, &qi->res, qi)
                        : cpaDcCompressData2(qi->h, qi->sess, qi->src, qi->dst, &op, &qi->res, qi);
        if (st == CPA_STATUS_RETRY) {
            icp_sal_DcPollInstance(qi->h, 0);
            if (now_ns() > deadline) {
                retire(qi, "ring full until timeout");
                return -1;
            }
        }
    } while (st == CPA_STATUS_RETRY);
    if (st != CPA_STATUS_SUCCESS) {
        log_err(qi->decomp, "submit", st);
        failed(qi);
        return -1;
    }
    struct timespec ts = {0, POLL_SLEEP_NS};
    while (!__atomic_load_n(&qi->done, __ATOMIC_ACQUIRE)) {
        icp_sal_DcPollInstance(qi->h, 0);
        if (__atomic_load_n(&qi->done, __ATOMIC_ACQUIRE))
            break;
        if (now_ns() > deadline) {
            retire(qi, "request timed out");
            return -1;
        }
        nanosleep(&ts, NULL);
    }
    if (qi->res.status == CPA_DC_OK && qi->cb_status != CPA_STATUS_SUCCESS) {
        log_err(qi->decomp, "callback", qi->cb_status);
        failed(qi);
        return -1;
    }
    if (qi->res.status != CPA_DC_OK) {
        /* overflow = incompressible, handled by the caller; a block QAT cannot decode is not a device fault */
        if (hw_fault(qi->res.status) || (!qi->decomp && qi->res.status != CPA_DC_OVERFLOW)) {
            log_err(qi->decomp, "result", qi->res.status);
            failed(qi);
        }
        return -2;
    }
    qi->errs = 0;
    return 0;
}

/* Add one request's result: hw = hardware output, or NULL to keep the n input bytes as literals. */
static int merge_piece(struct merger *m, const uint8_t *in, int n, const uint8_t *hw, int hw_len, int *saved)
{
    m->in_len += n;
    if (merge_add(m, in + n, hw, hw ? hw_len : n) < 0)
        return -1;
    if (hw)
        *saved += n - hw_len;
    return 0;
}

static int merge_done(struct merger *m, int saved, const void *src, int src_len, void *dst, int dst_cap)
{
    return saved > 0 ? merge_finish(m) : store_literals(src, src_len, dst, dst_cap);
}

int qlz4_merge(const void *src, int src_len, const void *hw, const int *hw_len, int npieces, void *dst, int dst_cap)
{
    struct merger m;
    int saved = 0;
    const uint8_t *h = hw;
    merge_init(&m, dst, dst_cap);
    for (int i = 0, off = 0; i < npieces; i++, off += QLZ4_MAX_IN) {
        int n = src_len - off < (int)QLZ4_MAX_IN ? src_len - off : (int)QLZ4_MAX_IN;
        if (n <= 0 || merge_piece(&m, (const uint8_t *)src + off, n, hw_len[i] < 0 ? NULL : h, hw_len[i], &saved) < 0)
            return -1;
        if (hw_len[i] > 0)
            h += hw_len[i];
    }
    return merge_done(&m, saved, src, src_len, dst, dst_cap);
}

int qlz4_compress(const void *src, int src_len, void *dst, int dst_cap)
{
    if (!g_pool[0].n || src_len <= 0)
        return -1;
    struct qinst *qi = get_inst(&g_pool[0]);
    if (!qi)
        return qlz4_live() ? QLZ4_BUSY : -1;
    struct merger m;
    int ret = -1, saved = 0, off;
    merge_init(&m, dst, dst_cap);
    for (off = 0; off < src_len; off += QLZ4_MAX_IN) {
        int n = src_len - off < (int)QLZ4_MAX_IN ? src_len - off : (int)QLZ4_MAX_IN;
        const uint8_t *in = (const uint8_t *)src + off;
        memcpy(qi->src->pBuffers[0].pData, in, n);
        int r = run(qi, n);
        /* No gain: keep the piece as literals instead of merging hundreds of literal blocks. */
        if ((r == 0 && qi->res.produced >= (Cpa32U)n) || (r == -2 && qi->res.status == CPA_DC_OVERFLOW)) {
            if (merge_piece(&m, in, n, NULL, 0, &saved) < 0)
                break;
        } else if (r == 0 && qi->res.consumed == (Cpa32U)n) {
            if (merge_piece(&m, in, n, qi->dst->pBuffers[0].pData, qi->res.produced, &saved) < 0)
                break;
        } else
            break;
    }
    pthread_mutex_unlock(&qi->lock);
    if (off >= src_len)
        ret = merge_done(&m, saved, src, src_len, dst, dst_cap);
    __atomic_fetch_add(ret > 0 ? &g_stats.comp_ok : &g_stats.comp_fallback, 1, __ATOMIC_RELAXED);
    if (ret > 0 && saved <= 0)
        __atomic_fetch_add(&g_stats.comp_raw, 1, __ATOMIC_RELAXED);
    return ret;
}

/* QAT decodes match offsets up to 32 KiB (its own output stays below), liblz4 uses
 * up to 64 KiB; the first 64 KiB of output show it for most liblz4 blocks. */
#define QAT_MAX_OFFSET 32767
#define QAT_SCAN_OUT   (64 << 10)
int qlz4_decodable(const void *src, int n)
{
    const uint8_t *p = src, *end = p + n;
    int pos = 0;
    while (p < end && pos < QAT_SCAN_OUT) {
        uint8_t tok = *p++;
        int lit = read_len(&p, end, tok >> 4);
        if (lit < 0 || end - p < lit + 2)
            return 1; /* last sequence, or malformed: leave it to the decoder */
        p += lit;
        if ((p[0] | p[1] << 8) > QAT_MAX_OFFSET)
            return 0;
        p += 2;
        int ml = read_len(&p, end, tok & 15);
        if (ml < 0)
            return 1;
        pos += lit + ml + 4;
    }
    return 1;
}

int qlz4_decompress(const void *src, int src_len, void *dst, int dst_cap)
{
    if (!g_pool[1].n || src_len <= 0 || (unsigned)src_len + 4 > QLZ4_BUF_SZ || (unsigned)dst_cap > QLZ4_MAX_IN)
        return -1;
    struct qinst *qi = get_inst(&g_pool[1]);
    if (!qi)
        return __atomic_load_n(&g_pool[1].live, __ATOMIC_RELAXED) ? QLZ4_BUSY : -1;
    int ret = -1;
    uint8_t *in = qi->src->pBuffers[0].pData;
    uint32_t blk = src_len;
    memcpy(in, &blk, 4);
    memcpy(in + 4, src, src_len);
    if (run(qi, src_len + 4) == 0 && qi->res.produced == (Cpa32U)dst_cap && qi->res.consumed == (Cpa32U)src_len + 4) {
        memcpy(dst, qi->dst->pBuffers[0].pData, qi->res.produced);
        ret = qi->res.produced;
    }
    pthread_mutex_unlock(&qi->lock);
    __atomic_fetch_add(ret >= 0 ? &g_stats.decomp_ok : &g_stats.decomp_fallback, 1, __ATOMIC_RELAXED);
    return ret;
}

void qlz4_get_stats(struct qlz4_stats *s)
{
    s->comp_ok = __atomic_load_n(&g_stats.comp_ok, __ATOMIC_RELAXED);
    s->comp_fallback = __atomic_load_n(&g_stats.comp_fallback, __ATOMIC_RELAXED);
    s->comp_raw = __atomic_load_n(&g_stats.comp_raw, __ATOMIC_RELAXED);
    s->decomp_ok = __atomic_load_n(&g_stats.decomp_ok, __ATOMIC_RELAXED);
    s->decomp_fallback = __atomic_load_n(&g_stats.decomp_fallback, __ATOMIC_RELAXED);
}

int qlz4_live(void)
{
    return __atomic_load_n(&g_pool[0].live, __ATOMIC_RELAXED);
}

int qlz4_decomp_live(void)
{
    return __atomic_load_n(&g_pool[1].live, __ATOMIC_RELAXED);
}
