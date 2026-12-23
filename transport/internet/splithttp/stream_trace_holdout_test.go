package splithttp

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// The weights describe how many 8 KiB application writes were ready before a
// Chromium upload opportunity drained its current frame. They were fitted by
// exponentiated-gradient (KL) fitting to the aggregate frame-size histogram of
// chrome-run1 and chrome-run2 only. chrome-run3 below is the untouched holdout.
//
// Keep these as a schedule model, not as frame-output rules: every predicted
// frame is still produced by framePacker, and the workload probabilities live
// outside it.
var chromiumScheduleWeights = map[int]float64{
	1: 0.69848156, 2: 0.12785008, 3: 0.01727704, 4: 0.05598575,
	6: 0.02946923, 8: 0.05363588, 9: 0.00536359, 10: 0.00571421,
	14: 0.00622268,
}

type recordedFrameHistogram struct {
	counts map[int]int
	total  int
}

func loadChromeUploadHistogram(t *testing.T, path string) recordedFrameHistogram {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var trace struct {
		Connections []struct {
			ID     int
			Events []struct {
				Layer   string `json:"layer"`
				Dir     string `json:"dir"`
				Type    string `json:"type"`
				DataLen int    `json:"data_len"`
			}
		}
	}
	if err := json.Unmarshal(data, &trace); err != nil {
		t.Fatal(err)
	}
	// The first upload connection carries the 2 MiB stream of 8 KiB source
	// writes. Other connections carry 64 KiB writes, downloads, teardown and
	// cancellation traffic and are outside this model.
	for _, c := range trace.Connections {
		h := recordedFrameHistogram{counts: make(map[int]int)}
		sum := 0
		for _, e := range c.Events {
			if e.Layer == "h2" && e.Dir == "c2s" && e.Type == "DATA" && e.DataLen > 0 {
				h.counts[e.DataLen]++
				h.total++
				sum += e.DataLen
			}
		}
		if sum == 2<<20 && h.total >= 200 && h.total < 300 {
			return h
		}
	}
	t.Fatalf("%s: no 2 MiB 8 KiB upload trace", path)
	return recordedFrameHistogram{}
}

// packerHistogram drives framePacker with each scheduling scenario. For a
// scenario in which k writes are already available at a drain opportunity,
// the packer emits every full frame it can form and then one partial frame.
func packerHistogram(weights map[int]float64) map[int]float64 {
	out := make(map[int]float64)
	for writes, weight := range weights {
		p := newFramePacker(0)
		frames, size := p.offer(writes * 8192)
		scenario := make(map[int]int)
		n := 0
		for i := 0; i < frames; i++ {
			p.consume()
			scenario[size]++
			n++
		}
		if tail := p.flush(); tail > 0 {
			scenario[tail]++
			n++
		}
		if p.pending() != 0 {
			panic("framePacker retained bytes after flush")
		}
		for length, count := range scenario {
			// Normalize each scenario by its frame count so weight is the
			// share of drain opportunities, independent of burst length.
			out[length] += weight * float64(count) / float64(n)
		}
	}
	return out
}

func histogramTV(recorded recordedFrameHistogram, predicted map[int]float64) float64 {
	var sum float64
	predTotal := 0.0
	for _, p := range predicted {
		predTotal += p
	}
	keys := make(map[int]struct{})
	for k := range recorded.counts {
		keys[k] = struct{}{}
	}
	for k := range predicted {
		keys[k] = struct{}{}
	}
	for k := range keys {
		sum += math.Abs(float64(recorded.counts[k])/float64(recorded.total) - predicted[k]/predTotal)
	}
	return sum / 2
}

func TestChromiumPackerScheduleHoldout(t *testing.T) {
	root := filepath.Join("..", "..", "..", "docs", "evidence", "chrome159")
	model := packerHistogram(chromiumScheduleWeights)

	// A constant 8 KiB hypothesis is the old boundary-only shape. It is not a
	// valid stand-in for Chrome, whose frame lengths vary both above and below
	// that boundary.
	eightKiBOnly := map[int]float64{8192: 1}
	for run := 1; run <= 3; run++ {
		recorded := loadChromeUploadHistogram(t, filepath.Join(root, "chrome-run"+string(rune('0'+run))+".json"))
		tv := histogramTV(recorded, model)
		t.Logf("run%d frames=%d modelTV=%.4f eightKiBOnlyTV=%.4f",
			run, recorded.total, tv, histogramTV(recorded, eightKiBOnly))
		if run == 3 {
			if tv > 0.15 {
				t.Fatalf("run3 holdout TV %.4f exceeds 0.15", tv)
			}
			if tv >= histogramTV(recorded, eightKiBOnly) {
				t.Fatalf("holdout model %.4f does not improve on the 8 KiB-only baseline", tv)
			}
		}
		if tv > 0.15 {
			t.Fatalf("run%d fit TV %.4f exceeds 0.15", run, tv)
		}
	}
}

func TestPackerScheduleWeightsAreNormalized(t *testing.T) {
	sum := 0.0
	for writes, weight := range chromiumScheduleWeights {
		if writes <= 0 || weight <= 0 {
			t.Fatalf("invalid schedule entry %d:%g", writes, weight)
		}
		sum += weight
	}
	if math.Abs(sum-1) > 1e-6 {
		t.Fatalf("schedule weights sum to %.8f, want 1", sum)
	}
}
