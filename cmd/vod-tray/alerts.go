package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const trayAlertInterval = 30 * time.Second
const trayAlertPageSize = 50

type trayAlertJob struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

// Only adjacent observations of the same owned Core can establish a job
// transition. A bounded recent page is not a complete job history.
type trayAlertState struct {
	instance  string
	active    map[string]struct{}
	diskKnown bool
	diskLow   bool
}

type trayAlert struct {
	text    string
	warning bool
}

func (s *trayAlertState) bind(instance string) {
	if s.instance != instance {
		*s = trayAlertState{instance: instance}
	}
}

func (s *trayAlertState) observe(items []trayAlertJob, free, reserve *uint64) trayAlert {
	var succeeded, failed, review, canceled int
	if items == nil {
		s.active = nil // a failed read breaks the transition chain
	} else {
		next := make(map[string]struct{}, len(items))
		seen := make(map[string]struct{}, len(items))
		valid := len(items) <= trayAlertPageSize
		for _, j := range items {
			if j.ID == "" || len(j.ID) > 128 {
				valid = false
				break
			}
			if _, duplicate := seen[j.ID]; duplicate {
				valid = false
				break
			}
			seen[j.ID] = struct{}{}
			switch j.State {
			case "queued", "running", "waiting_space":
				next[j.ID] = struct{}{}
			default:
				if _, wasActive := s.active[j.ID]; !wasActive {
					continue
				}
				switch j.State {
				case "succeeded":
					succeeded++
				case "failed":
					failed++
				case "needs_review":
					review++
				case "canceled":
					canceled++
				}
			}
		}
		if valid {
			s.active = next
		} else {
			s.active = nil
			succeeded, failed, review, canceled = 0, 0, 0, 0
		}
	}
	var parts []string
	if succeeded+failed+review+canceled > 0 {
		parts = append(parts, fmt.Sprintf("Observed recent jobs: %d succeeded, %d failed, %d need review, %d canceled.", succeeded, failed, review, canceled))
	}
	warning := failed+review > 0
	// Missing disk observations are unknown, not recovery from a low-space
	// episode. Report initial low space and later crossings only once.
	if free != nil && reserve != nil {
		low := *free <= *reserve
		if low && (!s.diskKnown || !s.diskLow) {
			parts = append(parts, "Local media storage is at or below Core's reserve. Check free space before starting more jobs.")
			warning = true
		}
		s.diskKnown, s.diskLow = true, low
	}
	return trayAlert{text: strings.Join(parts, "\n"), warning: warning}
}

// This is called only by the opt-in tray worker. Never start Core or invoke
// provider routes here; the existing owner check brackets both local reads.
func (c *controller) pollTrayAlerts(s *trayAlertState) trayAlert {
	s.bind(c.instance)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.ownedHealth(ctx); err != nil {
		s.active = nil
		return trayAlert{}
	}
	var jobs struct {
		Items []trayAlertJob `json:"items"`
	}
	if err := c.request(ctx, http.MethodGet, fmt.Sprintf("/api/v1/jobs?limit=%d", trayAlertPageSize), &jobs); err != nil {
		jobs.Items = nil
	}
	var disk struct {
		Free    *uint64 `json:"free_bytes"`
		Reserve *uint64 `json:"reserve_bytes"`
	}
	if err := c.request(ctx, http.MethodGet, "/api/v1/storage", &disk); err != nil {
		disk.Free, disk.Reserve = nil, nil
	}
	if _, err := c.ownedHealth(ctx); err != nil {
		s.active = nil
		return trayAlert{}
	}
	return s.observe(jobs.Items, disk.Free, disk.Reserve)
}
