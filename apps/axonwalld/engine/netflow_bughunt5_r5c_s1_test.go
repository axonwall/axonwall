// R5-C-S1 regression tests (round-5 fix run). The UDP read loop used
// to decode synchronously in serveUDP, so one template-heavy flood
// occupied every reader while legitimate datagrams waited in the
// socket buffer. serveUDP now only enqueues into a bounded,
// per-exporter-fair ingest queue (drop-newest + shed counter +
// rate-limited warning), and a pool of workers drains it round-robin
// across exporters. These tests exercise that queue directly — no UDP
// socket is involved, so they run in this sandbox (all UDP sendto on
// loopback fails EPERM here; see TestR5C_S1_TemplateFloodStarvesLegitFlows
// for the live end-to-end repro, which self-skips here).

package engine

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"strings"
	"testing"
	"time"
)

// r5s1V5Packet builds a 1-flow NetFlow v5 datagram with the given
// flow sequence number (the decoder rejects an exact duplicate of
// the immediately preceding sequence per exporter, so flood/legit
// packets in these tests each carry a distinct sequence).
func r5s1V5Packet(seq uint32) []byte {
	pkt := encodeSyntheticNetFlowV5([]FlowRecord{{
		SrcIP: "10.0.0.5", DstIP: "8.8.8.8",
		SrcPort: 12345, DstPort: 443, Protocol: 6,
		Bytes: 100, Packets: 1,
	}})
	binary.BigEndian.PutUint32(pkt[16:20], seq)
	return pkt
}

// r5s1FloodPacket builds one 5000-definition v9 template-flood
// datagram with the given sequence number. Measured cost on this
// machine: ~18 ms of decode per datagram (BenchmarkR5C_S1_FloodDecodeCost),
// so 400 of them occupy the old inline read loop for ~6-7 s.
func r5s1FloodPacket(seq uint32) []byte {
	return r5cV9TemplateFlood(0, seq, 5000)
}

// TestR5C_S1_IngestQueueBound — (a) the queue bound: the queue fills
// and further datagrams are shed instead of growing without bound,
// both at the per-exporter cap and at the global cap.
func TestR5C_S1_IngestQueueBound(t *testing.T) {
	t.Run("per-exporter cap sheds the flooder", func(t *testing.T) {
		rt := r5cListener(t)
		pkt := r5s1V5Packet(1)
		for i := 0; i < 2000; i++ {
			rt.ingestQueue().enqueue("10.9.9.9", pkt)
		}
		depth, shed := rt.ingestStats()
		if depth != maxIngestQueuePerExporter {
			t.Fatalf("expected queue depth %d (per-exporter cap), got %d", maxIngestQueuePerExporter, depth)
		}
		if want := uint64(2000 - maxIngestQueuePerExporter); shed != want {
			t.Fatalf("expected %d shed datagrams, got %d", want, shed)
		}
		if depth > maxIngestQueueDatagrams {
			t.Fatalf("queue depth %d exceeds the global cap %d", depth, maxIngestQueueDatagrams)
		}
	})

	t.Run("global cap sheds across exporters", func(t *testing.T) {
		rt := r5cListener(t)
		pkt := r5s1V5Packet(1)
		// 10 exporters x 128 each = 1280 offered; the global cap
		// (1024) must bind before any exporter exceeds its own cap.
		for e := 0; e < 10; e++ {
			ip := "10.0.0." + string(rune('1'+e))
			for i := 0; i < maxIngestQueuePerExporter; i++ {
				rt.ingestQueue().enqueue(ip, pkt)
			}
		}
		depth, shed := rt.ingestStats()
		if depth != maxIngestQueueDatagrams {
			t.Fatalf("expected queue depth %d (global cap), got %d", maxIngestQueueDatagrams, depth)
		}
		if want := uint64(10*maxIngestQueuePerExporter - maxIngestQueueDatagrams); shed != want {
			t.Fatalf("expected %d shed datagrams, got %d", want, shed)
		}
	})

	t.Run("distinct-exporter tracking is capped", func(t *testing.T) {
		rt := r5cListener(t)
		pkt := r5s1V5Packet(1)
		for e := 0; e < maxIngestQueueExporters+50; e++ {
			ip := fmt.Sprintf("10.1.%d.%d", e/256, e%256)
			rt.ingestQueue().enqueue(ip, pkt)
		}
		depth, shed := rt.ingestStats()
		if depth != maxIngestQueueExporters {
			t.Fatalf("expected depth %d (exporter-tracking cap), got %d", maxIngestQueueExporters, depth)
		}
		if shed != 50 {
			t.Fatalf("expected 50 shed datagrams from untracked exporters, got %d", shed)
		}
	})
}

// TestR5C_S1_ShedCounterAndWarning — (b) the drop/shedding path: a
// shed datagram increments the shed counter (listener + manager) and
// logs a warning, and the queued work is untouched (drop-newest, not
// drop-oldest).
func TestR5C_S1_ShedCounterAndWarning(t *testing.T) {
	mgr := NewNetFlowManager(t.TempDir(), nil, nil, nil, nil, nil)
	rt := r5cListener(t)
	pkt := r5s1V5Packet(1)

	// Fill this exporter's 128 slots without logging (direct queue
	// enqueue bypasses the manager's log path).
	for i := 0; i < maxIngestQueuePerExporter; i++ {
		if !rt.ingestQueue().enqueue("10.9.9.9", pkt) {
			t.Fatalf("enqueue %d unexpectedly shed", i)
		}
	}

	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// The 129th datagram from the same exporter must shed.
	mgr.enqueueIngest(rt, "10.9.9.9", pkt)
	depth, shed := rt.ingestStats()
	if depth != maxIngestQueuePerExporter {
		t.Fatalf("expected depth to stay at the per-exporter cap %d, got %d", maxIngestQueuePerExporter, depth)
	}
	if shed != 1 {
		t.Fatalf("expected shed counter 1, got %d", shed)
	}
	if got := mgr.totalIngestShed.Load(); got != 1 {
		t.Fatalf("expected manager shed counter 1, got %d", got)
	}
	if !strings.Contains(buf.String(), "shedding") || !strings.Contains(buf.String(), "10.9.9.9") {
		t.Fatalf("expected a shed warning naming the exporter, got log %q", buf.String())
	}

	// The warning is rate-limited: a burst of further sheds must not
	// produce a burst of log lines.
	buf.Reset()
	for i := 0; i < 50; i++ {
		mgr.enqueueIngest(rt, "10.9.9.9", pkt)
	}
	if lines := strings.Count(buf.String(), "shedding"); lines != 0 {
		t.Fatalf("expected no further shed warning within the rate-limit window, got %d", lines)
	}
	if _, shed := rt.ingestStats(); shed != 51 {
		t.Fatalf("expected shed counter 51 after the burst, got %d", shed)
	}
}

// TestR5C_S1_PerExporterFairness — (c) per-exporter fairness: a flood
// from one exporter queued ahead of another exporter's datagrams must
// not starve them — the queue drains round-robin, one datagram per
// exporter per turn.
func TestR5C_S1_PerExporterFairness(t *testing.T) {
	rt := r5cListener(t)
	q := rt.ingestQueue()
	flood := r5s1FloodPacket(1)
	legit := r5s1V5Packet(1)

	// Worst case for the quiet exporter: the flooder fills its whole
	// 128-slot sub-queue first, then the legit exporter enqueues 10.
	for i := 0; i < maxIngestQueuePerExporter; i++ {
		if !q.enqueue("10.9.9.9", flood) {
			t.Fatalf("flood enqueue %d unexpectedly shed", i)
		}
	}
	for i := 0; i < 10; i++ {
		if !q.enqueue("10.0.0.5", legit) {
			t.Fatalf("legit enqueue %d unexpectedly shed", i)
		}
	}

	// Drain single-threaded: strict alternation is expected.
	var order []string
	for {
		item, ok := q.tryDequeue()
		if !ok {
			break
		}
		order = append(order, item.exporterIP)
	}
	if len(order) != maxIngestQueuePerExporter+10 {
		t.Fatalf("expected %d dequeued datagrams, got %d", maxIngestQueuePerExporter+10, len(order))
	}
	legitSeen := 0
	for i, ip := range order {
		if ip == "10.0.0.5" {
			legitSeen++
			if i == 0 {
				t.Fatalf("legit datagram dequeued first: round-robin must serve the flooder's head first, then alternate")
			}
		}
	}
	if legitSeen != 10 {
		t.Fatalf("expected all 10 legit datagrams to drain, got %d", legitSeen)
	}
	// Round-robin alternation: the quiet exporter's 10 datagrams must
	// all come out within the first 20 dequeues — not after the
	// flooder's 128. (Strict alternation puts the last one at index 19.)
	legitInFirst20 := 0
	for _, ip := range order[:20] {
		if ip == "10.0.0.5" {
			legitInFirst20++
		}
	}
	if legitInFirst20 != 10 {
		t.Fatalf("expected all 10 legit datagrams within the first 20 dequeues (round-robin), got %d; order: %v", legitInFirst20, order[:20])
	}
}

// TestR5C_S1_FloodDoesNotStarveLegitIngest — (d) end-to-end through
// the real ingest path (no UDP socket): 400 template-flood datagrams
// (~18 ms decode each, ~6-7 s of inline read-loop work) are enqueued
// ahead of 5 legitimate datagrams. The legit flows must still be
// ingested promptly — the flood is shed at the per-exporter cap and
// the workers interleave the quiet exporter — instead of waiting
// behind the whole flood as the old inline loop forced.
func TestR5C_S1_FloodDoesNotStarveLegitIngest(t *testing.T) {
	mgr := NewNetFlowManager(t.TempDir(), nil, nil, nil, nil, nil)
	rt := r5cListener(t)
	rt.stopCh = make(chan struct{})

	const floodN = 400
	// Enqueue BEFORE starting the workers, so the shed count is
	// exact (no worker drains a slot mid-enqueue).
	for i := 0; i < floodN; i++ {
		mgr.enqueueIngest(rt, "10.9.9.9", r5s1FloodPacket(uint32(i+1)))
	}
	for i := 0; i < 5; i++ {
		mgr.enqueueIngest(rt, "10.0.0.5", r5s1V5Packet(uint32(i+1)))
	}

	// The flood is shed at the per-exporter cap: 400 offered, 128
	// queued, 272 shed.
	if _, shed := rt.ingestStats(); shed != floodN-maxIngestQueuePerExporter {
		t.Fatalf("expected %d shed flood datagrams, got %d", floodN-maxIngestQueuePerExporter, shed)
	}

	start := time.Now()
	mgr.startIngestWorkers(rt, 2)
	defer func() {
		rt.closeIngest()
		mgr.wg.Wait()
	}()

	// Legit flows must be ingested promptly despite the flood ahead
	// of them: 2 s is ~1/3rd of the ~6-7 s the flood would cost the
	// old inline loop, and ~100x the ~2 flood decodes the
	// round-robin workers need before reaching them.
	deadline := start.Add(2 * time.Second)
	for {
		if mgr.totalFlowsIngest.Load() >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("legit flows starved: %d of 5 ingested after 2 s under a %d-packet template flood (flood pkts processed: %d)",
				mgr.totalFlowsIngest.Load(), floodN, mgr.totalPktsRecv.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// All 5 legit flows came from the quiet exporter.
	var legitFlows uint64
	for _, exp := range mgr.GetExporters() {
		if exp.ExporterIP == "10.0.0.5" {
			legitFlows = exp.FlowsReceived
		}
	}
	if legitFlows != 5 {
		t.Fatalf("expected 5 flows from exporter 10.0.0.5, got %d", legitFlows)
	}

	// The shed counts are visible in status (operator-visible).
	snap := mgr.GetStatus()
	if snap.IngestShedDatagrams != floodN-maxIngestQueuePerExporter {
		t.Fatalf("expected status IngestShedDatagrams %d, got %d", floodN-maxIngestQueuePerExporter, snap.IngestShedDatagrams)
	}
}
