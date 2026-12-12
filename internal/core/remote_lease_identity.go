package core

import (
	"bytes"

	"github.com/whiteexcellent/vod-automation/internal/remote"
)

// A heartbeat or Finish acknowledgement may change lifecycle fields only.
// Match the exact claimed job, not merely its owner/scope. The compact
// payload digest preserves field order and values, just like the durable
// resumable recovery journal. Never adopt a substituted payload after work
// has begun on the original lease.
func sameRemoteLeaseIdentity(claimed, observed remote.Job) bool {
	if claimed.ID != observed.ID || claimed.Scope != observed.Scope ||
		claimed.OwnerID != observed.OwnerID || claimed.Kind != observed.Kind ||
		claimed.Key != observed.Key || claimed.CreatedMS != observed.CreatedMS ||
		claimed.PayloadSHA256 == "" || claimed.PayloadSHA256 != observed.PayloadSHA256 ||
		observed.UpdatedMS < claimed.UpdatedMS {
		return false
	}
	want, err := remote.ResumablePayloadSHA256(claimed.Payload)
	got, gotErr := remote.ResumablePayloadSHA256(observed.Payload)
	return err == nil && gotErr == nil && want == got && want == claimed.PayloadSHA256
}

func validRemoteLeaseRenewal(claimed, observed remote.Job, lastUpdatedMS int64) bool {
	return sameRemoteLeaseIdentity(claimed, observed) &&
		observed.State == remote.StateLeased && observed.Reason == "" &&
		len(observed.Result) == 0 && observed.UpdatedMS >= lastUpdatedMS
}

func validRemoteLeaseFinish(claimed, observed remote.Job, state string, result []byte, lastUpdatedMS int64) bool {
	return sameRemoteLeaseIdentity(claimed, observed) &&
		observed.UpdatedMS >= lastUpdatedMS && observed.State == state &&
		observed.Reason == "" && bytes.Equal(observed.Result, result)
}
