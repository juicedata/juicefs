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

#ifndef QAT_LZ4_H
#define QAT_LZ4_H

#include <stdint.h>

struct qlz4_stats {
    uint64_t comp_ok, comp_fallback, decomp_ok, decomp_fallback;
    uint64_t comp_raw; /* of comp_ok: incompressible, stored as literals */
};

/* Returns the number of QAT compression instances (>0) or a negative error;
 * want_decomp also sets up decompression instances. */
int qlz4_init(int level, int want_decomp);
/* Every live instance is in use; the caller should use software for this block. */
#define QLZ4_BUSY (-3)
/* Raw LZ4 block (liblz4 LZ4_compress_default compatible); <0 means use software.
 * Blocks above 1 MiB are sent as several requests. */
int qlz4_compress(const void *src, int src_len, void *dst, int dst_cap);
/* The merge step of qlz4_compress on given hardware output, one piece per 1 MiB of src
 * (hw_len[i] < 0 keeps that piece as literals); needs no QAT device. */
int qlz4_merge(const void *src, int src_len, const void *hw, const int *hw_len, int npieces, void *dst, int dst_cap);
/* Decompress a raw LZ4 block of at most 1 MiB into exactly dst_cap bytes; returns dst_cap or <0 (use software). */
int qlz4_decompress(const void *src, int src_len, void *dst, int dst_cap);
/* 0 if the start of the block uses match offsets QAT cannot decode (written by liblz4). */
int qlz4_decodable(const void *src, int src_len);
void qlz4_get_stats(struct qlz4_stats *s);
/* Compression instances still in service; 0 once all have been retired. */
int qlz4_live(void);
/* Decompression instances still in service. */
int qlz4_decomp_live(void);

#endif
