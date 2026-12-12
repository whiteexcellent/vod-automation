package diagnostics

import (
	"testing"
	"time"
)

func TestWindowsCoreAndDiskObservations(t *testing.T) {
	var h HealthStore
	var s WindowsCoreSampler
	s.Sample(&h)
	// Windows process CPU time and wall-clock observations can have coarser
	// resolution than two adjacent calls. Model the real periodic sampler.
	time.Sleep(10 * time.Millisecond)
	s.Sample(&h)
	if err := SampleWindowsDisk(&h, t.TempDir(), 4096); err != nil {
		t.Fatal(err)
	}
	out := h.Snapshot(time.Now(), time.Minute)
	for _, m := range []Metric{ResidentBytes, CPUPercent, DiskTotalBytes, DiskBytesFree, DiskReserveBytes} {
		if out[m].State != "current" {
			t.Fatal(m, out[m])
		}
	}
}
