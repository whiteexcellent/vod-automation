//go:build windows

package main

import "github.com/whiteexcellent/vod-automation/internal/diagnostics"

type windowsDiagnosticsSampler struct {
	core diagnostics.WindowsCoreSampler
}

func newDiagnosticsPlatformSampler() diagnosticsPlatformSampler {
	return &windowsDiagnosticsSampler{}
}

func (s *windowsDiagnosticsSampler) Sample(store *diagnostics.HealthStore, dataDir string, reserveBytes uint64) {
	if s == nil || store == nil {
		return
	}
	s.core.Sample(store)
	_ = diagnostics.SampleWindowsDisk(store, dataDir, reserveBytes)
}
