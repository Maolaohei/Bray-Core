// SPDX-License-Identifier: MPL-2.0
// Bray-Core XDP kernel defense.
//
// One XDP program. Default action is always XDP_PASS: only a packet whose
// destination port is in xdp_ports (the protected listening ports) can be
// dropped. Everything else (including all parse failures) is passed through.

#include "bpf_helpers.h"

#define ETH_P_IP 0x0800
#define ETH_P_IPV6 0x86dd
#define ETH_P_8021Q 0x8100
#define ETH_P_8021AD 0x88a8
#define IPPROTO_TCP 6
#define IPPROTO_UDP 17

#define XDP_ABORTED 0
#define XDP_DROP 1
#define XDP_PASS 2

#define PORT_MASK_TCP 1
#define PORT_MASK_UDP 2

/* xdp_stats per-CPU array indices. Keep in sync with loader_linux.go. */
#define STAT_TOTAL 0
#define STAT_DROP_FLAG 1
#define STAT_DROP_SYN 2
#define STAT_DROP_UDP 3
#define STAT_PROTECTED_HIT 4
#define STAT_COUNT 5

struct ethhdr {
	__u8 h_dest[6];
	__u8 h_source[6];
	__u16 h_proto;
} __attribute__((packed));

struct vlan_hdr {
	__u16 h_vlan_TCI;
	__u16 h_vlan_encapsulated_proto;
} __attribute__((packed));

struct iphdr {
	__u8 version_ihl;
	__u8 tos;
	__u16 tot_len;
	__u16 id;
	__u16 frag_off;
	__u8 ttl;
	__u8 protocol;
	__u16 check;
	__u32 saddr;
	__u32 daddr;
} __attribute__((packed));

struct ipv6hdr_min {
	__u8 ver_prio; /* high nibble is the version */
	__u8 flow[3];
	__u16 payload_len;
	__u8 nexthdr;
	__u8 hop_limit;
	__u8 saddr[16];
	__u8 daddr[16];
} __attribute__((packed));

struct tcphdr_min {
	__u16 source;
	__u16 dest;
	__u32 seq;
	__u32 ack_seq;
	__u8 doff_res;
	__u8 flags;
	__u16 window;
	__u16 check;
	__u16 urg_ptr;
} __attribute__((packed));

struct udphdr_min {
	__u16 source;
	__u16 dest;
	__u16 len;
	__u16 check;
} __attribute__((packed));

/* Key for the per-source, per-destination-port SYN token bucket. IPv4 uses
 * addr[0] and leaves addr[1..3] zero; IPv6 fills all four words. Family and
 * dport make buckets from different ports distinct. */
struct flow_key {
	__u32 addr[4];
	__u32 family;
	__u16 dport;
	__u16 pad;
};

struct syn_bucket {
	__u64 last_ns;
	__u32 tokens;
	__u32 pad;
};

/* Per-destination-port SYN bucket policy. Missing entry or zero rate means
 * the SYN bucket is disabled for that port. */
struct syn_limit {
	__u32 rate;
	__u32 burst;
};

/* Value of xdp_cfg[0]. Field order must match loader_linux.go's cfgValue. */
struct xdp_cfg {
	__u32 syn_rate;       /* packets per second per source IP, 0 = disabled */
	__u32 syn_burst;      /* bucket size, set by the loader */
	__u32 tcp_flag_filter;
	__u32 udp_filter;
};

struct lpm_v4_key {
	__u32 prefixlen;
	__u32 addr;
};

struct lpm_v6_key {
	__u32 prefixlen;
	__u8 addr[16];
};

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 1024);
	__type(key, __u16);
	__type(value, __u8);
} xdp_ports SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 65536);
	__type(key, struct flow_key);
	__type(value, struct syn_bucket);
} xdp_syn SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 1024);
	__type(key, __u16);
	__type(value, struct syn_limit);
} xdp_syn_limit SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 8);
	__type(key, __u32);
	__type(value, __u64);
} xdp_stats SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct xdp_cfg);
} xdp_cfg SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LPM_TRIE);
	__uint(max_entries, 1024);
	__type(key, struct lpm_v4_key);
	__type(value, __u8);
	__uint(map_flags, BPF_F_NO_PREALLOC);
} xdp_exempt_v4 SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LPM_TRIE);
	__uint(max_entries, 1024);
	__type(key, struct lpm_v6_key);
	__type(value, __u8);
	__uint(map_flags, BPF_F_NO_PREALLOC);
} xdp_exempt_v6 SEC(".maps");

static __always_inline void bump_stat(__u32 index)
{
	__u64 *counter = bpf_map_lookup_elem(&xdp_stats, &index);
	if (counter)
		*counter += 1;
}

static __always_inline int invalid_tcp_flags(__u8 flags)
{
	/* NULL, Xmas, SYN+FIN, SYN+RST, FIN+RST. SYN+ACK and plain ACK are
	 * deliberately not in the list. */
	if (flags == 0)
		return 1;
	if (flags == 0x29)
		return 1;
	if ((flags & 0x03) == 0x03)
		return 1;
	if ((flags & 0x06) == 0x06)
		return 1;
	if ((flags & 0x05) == 0x05)
		return 1;
	return 0;
}

static __always_inline int syn_rate_allow(struct flow_key *key)
{
	struct syn_limit *limit = bpf_map_lookup_elem(&xdp_syn_limit, &key->dport);
	if (!limit || limit->rate == 0 || limit->burst == 0)
		return 1;

	__u64 now = bpf_ktime_get_ns();
	struct syn_bucket *bucket = bpf_map_lookup_elem(&xdp_syn, key);
	if (!bucket) {
		struct syn_bucket fresh = {};
		fresh.last_ns = now;
		fresh.tokens = limit->burst - 1;
		bpf_map_update_elem(&xdp_syn, key, &fresh, BPF_ANY);
		return 1;
	}

	__u64 elapsed = now - bucket->last_ns;
	__u64 tokens;
	if (elapsed >= 1000000000ULL) {
		tokens = limit->burst;
	} else {
		tokens = (__u64)bucket->tokens + elapsed * (__u64)limit->rate / 1000000000ULL;
		if (tokens > limit->burst)
			tokens = limit->burst;
	}

	if (tokens == 0) {
		bucket->tokens = 0;
		return 0;
	}
	bucket->tokens = (__u32)(tokens - 1);
	bucket->last_ns = now;
	return 1;
}

static __always_inline int check_exempt4(__u32 saddr)
{
	struct lpm_v4_key key = {};
	key.prefixlen = 32;
	key.addr = saddr;
	return bpf_map_lookup_elem(&xdp_exempt_v4, &key) != 0;
}

static __always_inline int check_exempt6(struct ipv6hdr_min *ip6)
{
	struct lpm_v6_key key = {};
	key.prefixlen = 128;
	__builtin_memcpy(key.addr, ip6->saddr, 16);
	return bpf_map_lookup_elem(&xdp_exempt_v6, &key) != 0;
}

SEC("xdp")
int xdp_filter(struct xdp_md *ctx)
{
	void *data = (void *)(long)ctx->data;
	void *data_end = (void *)(long)ctx->data_end;
	struct ethhdr *eth = data;
	void *l3;
	__u16 eth_proto;

	bump_stat(STAT_TOTAL);

	if ((void *)(eth + 1) > data_end)
		return XDP_PASS;
	eth_proto = bpf_ntohs(eth->h_proto);
	l3 = (void *)eth + sizeof(struct ethhdr);

	/* Up to two stacked VLAN tags (802.1Q / 802.1ad). */
	if (eth_proto == ETH_P_8021Q || eth_proto == ETH_P_8021AD) {
		struct vlan_hdr *vlan = l3;
		if ((void *)(vlan + 1) > data_end)
			return XDP_PASS;
		eth_proto = bpf_ntohs(vlan->h_vlan_encapsulated_proto);
		l3 = (void *)vlan + sizeof(struct vlan_hdr);
		if (eth_proto == ETH_P_8021Q || eth_proto == ETH_P_8021AD) {
			struct vlan_hdr *vlan2 = l3;
			if ((void *)(vlan2 + 1) > data_end)
				return XDP_PASS;
			eth_proto = bpf_ntohs(vlan2->h_vlan_encapsulated_proto);
			l3 = (void *)vlan2 + sizeof(struct vlan_hdr);
		}
	}

	__u8 proto;
	void *l4;
	struct flow_key key = {};

	if (eth_proto == ETH_P_IP) {
		struct iphdr *iph = l3;
		__u32 ihl;
		__u16 frag;

		if ((void *)(iph + 1) > data_end)
			return XDP_PASS;
		if ((iph->version_ihl >> 4) != 4)
			return XDP_PASS;
		ihl = (__u32)(iph->version_ihl & 0x0f) << 2;
		if (ihl < sizeof(struct iphdr) || ihl > 60)
			return XDP_PASS;
		frag = bpf_ntohs(iph->frag_off);
		if (frag & 0x3fff)
			return XDP_PASS;
		proto = iph->protocol;
		l4 = (void *)iph + ihl;
		if (check_exempt4(iph->saddr))
			return XDP_PASS;
		key.addr[0] = iph->saddr;
		key.family = 4;
	} else if (eth_proto == ETH_P_IPV6) {
		struct ipv6hdr_min *ip6 = l3;
		if ((void *)(ip6 + 1) > data_end)
			return XDP_PASS;
		if ((ip6->ver_prio >> 4) != 6)
			return XDP_PASS;
		proto = ip6->nexthdr;
		if (proto != IPPROTO_TCP && proto != IPPROTO_UDP)
			return XDP_PASS;
		l4 = (void *)(ip6 + 1);
		if (check_exempt6(ip6))
			return XDP_PASS;
		__builtin_memcpy(key.addr, ip6->saddr, 16);
		key.family = 6;
	} else {
		return XDP_PASS;
	}

	if (proto != IPPROTO_TCP && proto != IPPROTO_UDP)
		return XDP_PASS;
	if ((void *)(l4 + 4) > data_end)
		return XDP_PASS;

	__u16 dport = bpf_ntohs(((__u16 *)l4)[1]);
	__u8 *mask = bpf_map_lookup_elem(&xdp_ports, &dport);
	if (!mask)
		return XDP_PASS;
	key.dport = dport;
	__u8 port_mask = *mask;
	bump_stat(STAT_PROTECTED_HIT);

	__u32 zero = 0;
	struct xdp_cfg *cfg = bpf_map_lookup_elem(&xdp_cfg, &zero);
	if (!cfg)
		return XDP_PASS;

	if (proto == IPPROTO_TCP) {
		struct tcphdr_min *tcp = l4;
		if ((void *)(tcp + 1) > data_end)
			return XDP_PASS;
		if (!(port_mask & PORT_MASK_TCP))
			return XDP_PASS;
		if (cfg->tcp_flag_filter && invalid_tcp_flags(tcp->flags)) {
			bump_stat(STAT_DROP_FLAG);
			return XDP_DROP;
		}
		if ((tcp->flags & 0x02) && !(tcp->flags & 0x10)) {
			if (!syn_rate_allow(&key)) {
				bump_stat(STAT_DROP_SYN);
				return XDP_DROP;
			}
		}
		return XDP_PASS;
	}

	/* UDP: only filter UDP when this protected port is not marked as a
	 * UDP/QUIC port (PORT_MASK_UDP). Unrelated UDP was passed above. */
	if (cfg->udp_filter && !(port_mask & PORT_MASK_UDP)) {
		bump_stat(STAT_DROP_UDP);
		return XDP_DROP;
	}
	return XDP_PASS;
}

char __license[] SEC("license") = "MPL-2.0";
