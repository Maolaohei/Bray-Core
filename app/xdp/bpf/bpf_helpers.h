/* Minimal BPF helper definitions for the Bray-Core XDP program.
 * We deliberately avoid depending on kernel headers: the object is built on
 * any host with clang using -target bpfel. */
#ifndef __BRAY_XDP_BPF_HELPERS_H
#define __BRAY_XDP_BPF_HELPERS_H

#define SEC(name) __attribute__((section(name), used))
#define __always_inline __attribute__((always_inline)) inline
#define __uint(name, val) int (*name)[val]
#define __type(name, val) typeof(val) *name

typedef unsigned char __u8;
typedef signed char __s8;
typedef unsigned short __u16;
typedef signed short __s16;
typedef unsigned int __u32;
typedef signed int __s32;
typedef unsigned long long __u64;
typedef signed long long __s64;

/* linux/bpf.h values used by the map definitions. */
#define BPF_MAP_TYPE_HASH 1
#define BPF_MAP_TYPE_ARRAY 2
#define BPF_MAP_TYPE_PERCPU_ARRAY 6
#define BPF_MAP_TYPE_LRU_HASH 9
#define BPF_MAP_TYPE_LPM_TRIE 11
#define BPF_F_NO_PREALLOC 1
#define BPF_ANY 0
#define BPF_NOEXIST 1
#define BPF_EXIST 2

struct xdp_md {
	__u32 data;
	__u32 data_end;
	__u32 data_meta;
	__u32 ingress_ifindex;
	__u32 rx_queue_index;
	__u32 egress_ifindex;
};

/* Helper IDs are stable ABI for the bpf syscall. */
static void *(*bpf_map_lookup_elem)(void *map, const void *key) = (void *)1;
static long (*bpf_map_update_elem)(void *map, const void *key,
				    const void *value, __u64 flags) = (void *)2;
static __u64 (*bpf_ktime_get_ns)(void) = (void *)5;

static __always_inline __u16 bpf_ntohs(__u16 v)
{
	return __builtin_bswap16(v);
}

#endif /* __BRAY_XDP_BPF_HELPERS_H */
