//go:build !windows

package main

import "github.com/whiteexcellent/vod-automation/internal/diagnostics"

type unavailableDiagnosticsSampler struct{}

func newDiagnosticsPlatformSampler() diagnosticsPlatformSampler {
	return unavailableDiagnosticsSampler{}
}

func (unavailableDiagnosticsSampler) Sample(*diagnostics.HealthStore, string, uint64) {}
