package xdp

import (
	"bytes"
	_ "embed"
	"testing"

	"github.com/cilium/ebpf"
)

//go:embed bpf/xdp_fw.bpf.o
var testBPFObject []byte

// TestEmbeddedBPFObject makes sure the committed ELF is well formed, the BTF
// map definitions match what loader_linux.go expects, and the program has the
// right type. It parses the object only and needs no privileges.
func TestEmbeddedBPFObject(t *testing.T) {
	spec, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(testBPFObject))
	if err != nil {
		t.Fatalf("load collection spec: %v", err)
	}
	prog := spec.Programs["xdp_filter"]
	if prog == nil {
		t.Fatalf("xdp_filter program missing; have %v", keysOfPrograms(spec.Programs))
	}
	if prog.Type != ebpf.XDP {
		t.Fatalf("program type = %v, want XDP", prog.Type)
	}
	if prog.SectionName != "xdp" {
		t.Fatalf("program section = %q, want xdp", prog.SectionName)
	}

	checks := []struct {
		name      string
		typ       ebpf.MapType
		maxEntry  uint32
		keySize   uint32
		valueSize uint32
	}{
		{"xdp_ports", ebpf.Hash, 1024, 2, 1},
		{"xdp_syn", ebpf.LRUHash, 65536, 24, 16},
		{"xdp_syn_limit", ebpf.Hash, 1024, 2, 8},
		{"xdp_stats", ebpf.PerCPUArray, 8, 4, 8},
		{"xdp_cfg", ebpf.Array, 1, 4, 16},
		{"xdp_exempt_v4", ebpf.LPMTrie, 1024, 8, 1},
		{"xdp_exempt_v6", ebpf.LPMTrie, 1024, 20, 1},
	}
	for _, c := range checks {
		m := spec.Maps[c.name]
		if m == nil {
			t.Errorf("map %s missing", c.name)
			continue
		}
		if m.Type != c.typ {
			t.Errorf("%s type = %v, want %v", c.name, m.Type, c.typ)
		}
		if m.MaxEntries != c.maxEntry {
			t.Errorf("%s max_entries = %d, want %d", c.name, m.MaxEntries, c.maxEntry)
		}
		if m.KeySize != c.keySize {
			t.Errorf("%s key_size = %d, want %d", c.name, m.KeySize, c.keySize)
		}
		if m.ValueSize != c.valueSize {
			t.Errorf("%s value_size = %d, want %d", c.name, m.ValueSize, c.valueSize)
		}
	}
}

func keysOfPrograms(m map[string]*ebpf.ProgramSpec) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
