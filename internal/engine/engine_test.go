package engine

import (
	"testing"
	"time"

	pp "github.com/anacrolix/torrent/peer_protocol"
)

func TestAllowOversizedMetadataHandshake(t *testing.T) {
	oversized := &pp.ExtendedHandshakeMessage{MetadataSize: 23_847_863}
	AllowOversizedMetadataHandshake(nil, oversized)
	if oversized.MetadataSize != 0 {
		t.Fatalf("expected MetadataSize cleared to 0, got %d", oversized.MetadataSize)
	}

	normal := &pp.ExtendedHandshakeMessage{MetadataSize: 1024 * 512}
	AllowOversizedMetadataHandshake(nil, normal)
	if normal.MetadataSize != 1024*512 {
		t.Fatalf("expected normal MetadataSize preserved, got %d", normal.MetadataSize)
	}

	// Nil message must not panic.
	AllowOversizedMetadataHandshake(nil, nil)
}

func TestRaiseFDLimit(t *testing.T) {
	cur, err := RaiseFDLimit(1024)
	if err != nil {
		t.Fatalf("RaiseFDLimit: %v", err)
	}
	if cur == 0 {
		t.Fatalf("expected positive FD limit, got %d", cur)
	}
}

func TestRateTrackerMovingWindow(t *testing.T) {
	rt := NewRateTracker(5 * time.Second)
	t0 := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	d0, u0 := rt.Record(t0, 0, 0)
	if d0 != 0 || u0 != 0 {
		t.Fatalf("first sample should yield 0 rates, got d=%v u=%v", d0, u0)
	}

	d1, u1 := rt.Record(t0.Add(2*time.Second), 2_000_000, 400_000)
	if d1 < 999_000 || d1 > 1_001_000 {
		t.Errorf("expected ~1 MB/s down, got %v", d1)
	}
	if u1 < 199_000 || u1 > 201_000 {
		t.Errorf("expected ~200 KB/s up, got %v", u1)
	}

	// Simulate a large gap exceeding the 5s window: must keep at least 2 samples
	// so the rate across the gap is still computed rather than dropping to 0.
	d2, _ := rt.Record(t0.Add(12*time.Second), 7_000_000, 400_000)
	if d2 < 499_000 || d2 > 501_000 {
		t.Errorf("expected ~500 KB/s across gap, got %v", d2)
	}
}
