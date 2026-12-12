package remote

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	localE2EEnabledEnv      = "VOD_REMOTE_LOCAL_E2E"
	localE2EChildProcessEnv = "VOD_REMOTE_LOCAL_E2E_CHILD"
	localE2ETimeout         = 80 * time.Second
	localE2EFileLimit       = int64(8 << 20)
	localE2ETempLimit       = int64(32 << 20)
	localE2EDataBytes       = 2*ResumableChunkBytes + 73
)

type localE2EAgentState struct {
	Credentials   Credentials          `json:"credentials"`
	Lease         Lease                `json:"lease"`
	Manifest      ArtifactBeginRequest `json:"manifest"`
	AttemptID     string               `json:"attempt_id"`
	PayloadSHA256 string               `json:"payload_sha256"`
}

type localE2EChildConfig struct {
	Mode        string
	Origin      string
	CertPath    string
	SourcePath  string
	StatePath   string
	ExpectedJob string
	Enrollment  string
}

type localE2EFailpoints struct {
	dropJob    string
	dropOffset int64
	dropped    atomic.Bool
	claims     atomic.Int32
	enrolls    atomic.Int32
	begins     atomic.Int32
	appends    atomic.Int32
	seals      atomic.Int32
	finishes   atomic.Int32
	recoveries atomic.Int32
	mu         sync.Mutex
	offsets    []int64
	failErr    chan error
}

func newLocalE2EFailpoints(jobID string, finalOffset int64) *localE2EFailpoints {
	return &localE2EFailpoints{dropJob: jobID, dropOffset: finalOffset, failErr: make(chan error, 1)}
}

func (p *localE2EFailpoints) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case ProtocolPrefix + "enroll":
			p.enrolls.Add(1)
		case ProtocolPrefix + "claim":
			p.claims.Add(1)
		case ProtocolPrefix + "finish":
			p.finishes.Add(1)
		case ProtocolPrefix + resumableRecover:
			p.recoveries.Add(1)
		case ProtocolPrefix + resumableBegin:
			p.begins.Add(1)
		case ProtocolPrefix + resumableSeal:
			p.seals.Add(1)
		case ProtocolPrefix + resumableAppend:
			p.appends.Add(1)
			offset, err := strconv.ParseInt(req.Header.Get(resumableOffsetHeader), 10, 64)
			p.mu.Lock()
			if err == nil {
				p.offsets = append(p.offsets, offset)
			} else {
				p.offsets = append(p.offsets, -1)
			}
			p.mu.Unlock()
			if err == nil && req.Header.Get(resumableJobHeader) == p.dropJob && offset == p.dropOffset && p.dropped.CompareAndSwap(false, true) {
				// Commit the real request into the receiver, then close the TLS
				// connection before the response reaches the agent process.
				recorder := httptest.NewRecorder()
				next.ServeHTTP(recorder, req)
				if recorder.Code != http.StatusOK {
					p.recordFailure(fmt.Errorf("lost-ACK failpoint did not commit: HTTP %d", recorder.Code))
				}
				conn, _, hijackErr := http.NewResponseController(w).Hijack()
				if hijackErr != nil {
					p.recordFailure(fmt.Errorf("lost-ACK failpoint could not close TLS response: %w", hijackErr))
					writeError(w, http.StatusServiceUnavailable, "unavailable")
					return
				}
				_ = conn.Close()
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}

func (p *localE2EFailpoints) recordFailure(err error) {
	select {
	case p.failErr <- err:
	default:
	}
}

func (p *localE2EFailpoints) appendOffsets() []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int64(nil), p.offsets...)
}

func TestRemoteLocalE2ECoordinatorAgent(t *testing.T) {
	if os.Getenv(localE2EEnabledEnv) != "1" {
		t.Skip("opt-in local two-process E2E; set VOD_REMOTE_LOCAL_E2E=1 to run once")
	}
	ctx, cancel := context.WithTimeout(context.Background(), localE2ETimeout)
	defer cancel()

	root := t.TempDir()
	dbPath := filepath.Join(root, "coordinator.sqlite")
	stageDir := filepath.Join(root, "stage")
	if err := os.Mkdir(stageDir, 0700); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(root, "agent-source.bin")
	statePath := filepath.Join(root, "agent-state.json")
	cert1Path := filepath.Join(root, "coordinator-cert-1.pem")
	cert2Path := filepath.Join(root, "coordinator-cert-2.pem")
	publishDir := filepath.Join(root, "publish")
	if err := os.Mkdir(publishDir, 0700); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, localE2EDataBytes)
	for i := range data {
		data[i] = byte((i*31 + i/ResumableChunkBytes*17) % 251)
	}
	if err := os.WriteFile(sourcePath, data, 0600); err != nil {
		t.Fatal(err)
	}

	coordinatorCfg := Config{LeaseTTL: 5 * time.Minute, AllowedKinds: []string{"media_download", "media_hls_download"}}
	store, err := Open(ctx, dbPath, coordinatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	var receiver *ResumableArtifacts
	var server *httptest.Server
	var client *Client
	var currentStore = store
	var currentReceiver *ResumableArtifacts
	t.Cleanup(func() {
		if client != nil {
			client.CloseIdleConnections()
		}
		if server != nil {
			server.Close()
		}
		if currentReceiver != nil {
			_ = currentReceiver.Close()
		}
		if currentStore != nil {
			_ = currentStore.Close()
		}
	})

	receiverCfg := ResumableArtifactConfig{Directory: stageDir, MaxFileBytes: localE2EFileLimit, MaxTotalBytes: localE2EFileLimit}
	receiver, err = OpenResumableArtifacts(ctx, store, receiverCfg)
	if err != nil {
		t.Fatal(err)
	}
	currentReceiver = receiver

	job1 := localE2EEnqueue(t, ctx, receiver, "local-e2e-final-ack")
	failpoints := newLocalE2EFailpoints(job1.ID, 2*ResumableChunkBytes)
	server, client = startLocalE2EServer(t, store, receiver, failpoints, cert1Path)
	enrollmentCode, err := store.IssueEnrollment(ctx, "studio", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	childCfg := localE2EChildConfig{Mode: "initial", Origin: server.URL, CertPath: cert1Path, SourcePath: sourcePath, StatePath: statePath, ExpectedJob: job1.ID, Enrollment: enrollmentCode}
	output := runLocalE2EChild(t, ctx, childCfg, 74)
	if !failpoints.dropped.Load() {
		t.Fatalf("final append acknowledgement was not dropped; child output: %s", output)
	}
	select {
	case failErr := <-failpoints.failErr:
		t.Fatalf("lost-ACK failpoint: %v", failErr)
	default:
	}
	state := readLocalE2EState(t, statePath)
	if state.Lease.Job.ID != job1.ID || state.Lease.Job.OwnerID != state.Credentials.Device.ID || state.AttemptID == "" || state.Manifest.Fence != state.Lease.Fence {
		t.Fatalf("agent did not persist the original transfer identity: job_match=%t owner_match=%t attempt_present=%t fence_match=%t", state.Lease.Job.ID == job1.ID, state.Lease.Job.OwnerID == state.Credentials.Device.ID, state.AttemptID != "", state.Manifest.Fence == state.Lease.Fence)
	}
	assertLocalE2EDurableIdentity(t, ctx, store, state, StateLeased)
	if got := failpoints.appendOffsets(); !equalLocalE2EOffsets(got, []int64{0, ResumableChunkBytes, 2 * ResumableChunkBytes}) {
		t.Fatalf("first agent process append offsets = %v", got)
	}
	if failpoints.claims.Load() != 1 || failpoints.enrolls.Load() != 1 || failpoints.begins.Load() != 1 {
		t.Fatalf("first process unexpectedly retried or changed identity: enroll=%d claim=%d begin=%d", failpoints.enrolls.Load(), failpoints.claims.Load(), failpoints.begins.Load())
	}

	// The final chunk committed before its acknowledgement was lost. An
	// explicit duplicate append must return the same durable receipt.
	status, err := client.BeginResumableArtifact(ctx, state.Credentials.Bearer, state.Manifest)
	if err != nil || status.Received != int64(len(data)) || status.Sealed || status.SHA256 != digest(data) {
		t.Fatalf("durable final chunk after lost ACK: %+v %v", status, err)
	}
	last := data[2*ResumableChunkBytes:]
	duplicate, err := client.AppendResumableArtifact(ctx, state.Credentials.Bearer, resumableAppendFixture(ArtifactLease{JobID: job1.ID, Fence: state.Lease.Fence, PayloadSHA256: state.Lease.Job.PayloadSHA256}, 2*ResumableChunkBytes, last))
	if err != nil || duplicate != status {
		t.Fatalf("duplicate final ACK: %+v %v, original %+v", duplicate, err, status)
	}

	// A second enrolled device in the same scope and a device in another scope
	// must both be unable to append or inspect this live lease.
	sameScope := enrolled(t, store, "studio")
	otherScope := enrolled(t, store, "elsewhere")
	lease := ArtifactLease{JobID: job1.ID, Fence: state.Lease.Fence, PayloadSHA256: state.Lease.Job.PayloadSHA256}
	if _, err = client.AppendResumableArtifact(ctx, sameScope.Bearer, resumableAppendFixture(lease, 2*ResumableChunkBytes, last)); !errors.Is(err, ErrConflict) {
		t.Fatalf("same-scope foreign device append = %v, want ErrConflict", err)
	}
	if _, err = client.AppendResumableArtifact(ctx, otherScope.Bearer, resumableAppendFixture(lease, 2*ResumableChunkBytes, last)); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-scope append = %v, want ErrConflict", err)
	}
	var durableReceived int64
	var durableProof string
	var durableSealed int
	if err = store.db.QueryRowContext(ctx, "SELECT received,prefix_proof,sealed FROM resumable_artifacts WHERE job_id=?", job1.ID).Scan(&durableReceived, &durableProof, &durableSealed); err != nil ||
		durableReceived != int64(len(data)) || durableProof != status.PrefixProof || durableSealed != 0 {
		t.Fatalf("denied devices changed the receipt: received=%d proof=%s sealed=%d err=%v", durableReceived, durableProof, durableSealed, err)
	}

	// A new agent process loads the same local identity and resumes. It does
	// not enroll, claim, or allocate another job/fence.
	resumeCfg := childCfg
	resumeCfg.Mode = "resume"
	resumeCfg.Enrollment = ""
	output = runLocalE2EChild(t, ctx, resumeCfg, 0)
	finished, err := store.Get(ctx, job1.ID)
	if err != nil || finished.State != StateSucceeded || finished.OwnerID != state.Credentials.Device.ID {
		t.Fatalf("resumed terminal job: %+v %v; child output: %s", finished, err, output)
	}
	resumedState := readLocalE2EState(t, statePath)
	if resumedState.Lease.Job.ID != state.Lease.Job.ID || resumedState.Credentials.Device.ID != state.Credentials.Device.ID || resumedState.Lease.Fence != state.Lease.Fence || resumedState.AttemptID != state.AttemptID {
		t.Fatal("agent restart changed the persisted job, device, fence or claim attempt")
	}
	var jobCount int
	if err = store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM remote_jobs").Scan(&jobCount); err != nil || jobCount != 1 {
		t.Fatalf("restart created another transfer identity: jobs=%d err=%v", jobCount, err)
	}
	assertLocalE2EDurableIdentity(t, ctx, store, state, StateSucceeded)
	if failpoints.claims.Load() != 1 || failpoints.enrolls.Load() != 1 || failpoints.finishes.Load() != 1 || failpoints.seals.Load() != 1 {
		t.Fatalf("restart created a new identity or repeated completion: enroll=%d claim=%d seal=%d finish=%d", failpoints.enrolls.Load(), failpoints.claims.Load(), failpoints.seals.Load(), failpoints.finishes.Load())
	}
	if got := failpoints.appendOffsets(); !equalLocalE2EOffsets(got, []int64{0, ResumableChunkBytes, 2 * ResumableChunkBytes, 2 * ResumableChunkBytes, 2 * ResumableChunkBytes, 2 * ResumableChunkBytes}) {
		t.Fatalf("restart retransmitted acknowledged chunks: %v", got)
	}
	if failpoints.begins.Load() != 3 {
		t.Fatalf("unexpected begin count after restart: %d", failpoints.begins.Load())
	}
	proof, err := receiver.PublishedStatus(ctx, "studio", job1.ID)
	if err != nil || !proof.Sealed || proof.Received != int64(len(data)) || proof.SHA256 != digest(data) {
		t.Fatalf("sealed publication proof: %+v %v", proof, err)
	}
	localE2EPublishAndVerify(t, ctx, receiver, root, publishDir, "studio", job1.ID, data, proof)

	// Cancellation must survive the agent's still-running process and prevent
	// append, finish and expired-lease recovery.
	job2 := localE2EEnqueue(t, ctx, receiver, "local-e2e-cancel")
	cancelCfg := childCfg
	cancelCfg.Mode = "cancel-wait"
	cancelCfg.ExpectedJob = job2.ID
	runLocalE2ECancelChild(t, ctx, cancelCfg, func() error {
		canceled, cancelErr := store.Cancel(ctx, job2.ID)
		if cancelErr != nil || canceled.State != StateNeedsReview || canceled.Reason != "cancel_requested" {
			return fmt.Errorf("cancel result: %+v %w", canceled, cancelErr)
		}
		return nil
	})
	canceled, err := store.Get(ctx, job2.ID)
	if err != nil || canceled.State != StateNeedsReview || canceled.Reason != "cancel_requested" {
		t.Fatalf("canceled job was requeued or changed: %+v %v", canceled, err)
	}

	// A third agent process commits one chunk and exits with an abnormal code.
	// Reopen both coordinator and receiver, advance the deterministic clock past
	// the old lease, then recover only the same job/device with a new fence.
	job3 := localE2EEnqueue(t, ctx, receiver, "local-e2e-agent-loss")
	crashCfg := childCfg
	crashCfg.Mode = "crash-after-first-ack"
	crashCfg.ExpectedJob = job3.ID
	output = runLocalE2EChild(t, ctx, crashCfg, 73)
	crashedState := readLocalE2EState(t, statePath)
	if crashedState.Lease.Job.ID != job3.ID || crashedState.Lease.Job.OwnerID != state.Credentials.Device.ID {
		t.Fatalf("crashed agent state identity: job_match=%t owner_match=%t; child output: %s", crashedState.Lease.Job.ID == job3.ID, crashedState.Lease.Job.OwnerID == state.Credentials.Device.ID, output)
	}
	oldFence := crashedState.Lease.Fence
	oldLeaseUntil := crashedState.Lease.Job.LeaseUntilMS
	if got, err := os.Stat(filepath.Join(stageDir, resumableStage(job3.ID))); err != nil || got.Size() != ResumableChunkBytes {
		t.Fatalf("crashed agent did not leave one durable chunk: %v %v", got, err)
	}

	client.CloseIdleConnections()
	server.Close()
	if err = receiver.Close(); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	client, server, receiver, store = nil, nil, nil, nil
	currentReceiver, currentStore = nil, nil

	store, err = Open(ctx, dbPath, coordinatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	currentStore = store
	receiver, err = OpenResumableArtifacts(ctx, store, receiverCfg)
	if err != nil {
		t.Fatal(err)
	}
	currentReceiver = receiver
	store.now = func() time.Time { return time.UnixMilli(oldLeaseUntil + 1) }
	needsReview, err := store.Get(ctx, job3.ID)
	if err != nil || needsReview.State != StateNeedsReview || needsReview.Reason != "lease_expired" {
		t.Fatalf("expired agent lease was not quarantined: %+v %v", needsReview, err)
	}
	recoveryProbe := newLocalE2EFailpoints("", -1)
	server, client = startLocalE2EServer(t, store, receiver, recoveryProbe, cert2Path)
	recoverCfg := childCfg
	recoverCfg.Mode = "recover"
	recoverCfg.Origin = server.URL
	recoverCfg.CertPath = cert2Path
	recoverCfg.ExpectedJob = job3.ID
	output = runLocalE2EChild(t, ctx, recoverCfg, 0)
	recoveredState := readLocalE2EState(t, statePath)
	if recoveredState.Lease.Job.ID != job3.ID || recoveredState.Lease.Job.OwnerID != state.Credentials.Device.ID || recoveredState.Lease.Fence == oldFence {
		t.Fatalf("recovery identity: job_match=%t owner_match=%t fence_rotated=%t; child output: %s", recoveredState.Lease.Job.ID == job3.ID, recoveredState.Lease.Job.OwnerID == state.Credentials.Device.ID, recoveredState.Lease.Fence != oldFence, output)
	}
	recoveredJob, err := store.Get(ctx, job3.ID)
	if err != nil || recoveredJob.State != StateSucceeded || recoveredJob.OwnerID != state.Credentials.Device.ID {
		t.Fatalf("recovered terminal job: %+v %v", recoveredJob, err)
	}
	assertLocalE2EDurableIdentity(t, ctx, store, recoveredState, StateSucceeded)
	if recoveryProbe.claims.Load() != 0 || recoveryProbe.enrolls.Load() != 0 || recoveryProbe.recoveries.Load() != 1 || recoveryProbe.finishes.Load() != 1 {
		t.Fatalf("recovery started a new enrollment/claim or skipped finish: enroll=%d claim=%d recover=%d finish=%d", recoveryProbe.enrolls.Load(), recoveryProbe.claims.Load(), recoveryProbe.recoveries.Load(), recoveryProbe.finishes.Load())
	}
	if got := recoveryProbe.appendOffsets(); !equalLocalE2EOffsets(got, []int64{ResumableChunkBytes, 2 * ResumableChunkBytes}) {
		t.Fatalf("recovery retransmitted acknowledged prefix: %v", got)
	}
	if recoveryProbe.begins.Load() != 1 || recoveryProbe.seals.Load() != 1 {
		t.Fatalf("unexpected recovery begin/seal count: %d/%d", recoveryProbe.begins.Load(), recoveryProbe.seals.Load())
	}
	recoveredProof, err := receiver.PublishedStatus(ctx, "studio", job3.ID)
	if err != nil || !recoveredProof.Sealed || recoveredProof.SHA256 != digest(data) || recoveredProof.Received != int64(len(data)) {
		t.Fatalf("recovered seal proof: %+v %v", recoveredProof, err)
	}
	localE2EPublishAndVerify(t, ctx, receiver, root, publishDir, "studio", job3.ID, data, recoveredProof)

	used, err := localE2ETreeBytes(root)
	if err != nil || used > localE2ETempLimit {
		t.Fatalf("temporary data usage = %d bytes, err=%v; cap=%d", used, err, localE2ETempLimit)
	}
}

// TestRemoteLocalE2EAgentProcess is invoked by the parent test binary as a
// separate OS process. It is a no-op during ordinary package test runs.
func TestRemoteLocalE2EAgentProcess(t *testing.T) {
	if os.Getenv(localE2EChildProcessEnv) != "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	client := localE2EChildClient(t)
	defer client.CloseIdleConnections()
	mode := os.Getenv("VOD_REMOTE_LOCAL_E2E_MODE")
	statePath := os.Getenv("VOD_REMOTE_LOCAL_E2E_STATE")
	sourcePath := os.Getenv("VOD_REMOTE_LOCAL_E2E_SOURCE")
	data, err := os.ReadFile(sourcePath)
	if err != nil || len(data) == 0 || int64(len(data)) > localE2EFileLimit {
		t.Fatalf("read bounded local source: %v", err)
	}

	switch mode {
	case "initial":
		code := os.Getenv("VOD_REMOTE_LOCAL_E2E_ENROLLMENT")
		credentials, err := client.Enroll(ctx, EnrollmentRequest{Code: code, Label: "local-e2e-agent"})
		if err != nil {
			t.Fatal(err)
		}
		attemptID, err := NewAttemptID()
		if err != nil {
			t.Fatal(err)
		}
		lease, err := client.Claim(ctx, credentials.Bearer, ClaimRequest{AttemptID: attemptID, Resumable: true})
		if err != nil || lease == nil || lease.Job.ID != os.Getenv("VOD_REMOTE_LOCAL_E2E_JOB") {
			t.Fatalf("initial claim: job_match=%t err=%v", lease != nil && lease.Job.ID == os.Getenv("VOD_REMOTE_LOCAL_E2E_JOB"), err)
		}
		state := localE2EAgentState{Credentials: credentials, Lease: *lease, Manifest: beginRequest(ArtifactLease{JobID: lease.Job.ID, Fence: lease.Fence, PayloadSHA256: lease.Job.PayloadSHA256}, data), AttemptID: attemptID}
		state.PayloadSHA256, err = ResumablePayloadSHA256(lease.Job.Payload)
		if err != nil {
			t.Fatal(err)
		}
		writeLocalE2EState(t, statePath, state)
		source := bytes.NewReader(data)
		status, err := client.UploadResumableArtifact(ctx, credentials.Bearer, state.Manifest, source)
		if !errors.Is(err, ErrUnavailable) || status.Received != 2*ResumableChunkBytes {
			t.Fatalf("expected one lost final ACK after two durable chunks: %+v %v", status, err)
		}
		os.Exit(74) // deterministic agent-process loss after the final ACK is dropped

	case "resume":
		state := readLocalE2EState(t, statePath)
		status, err := client.UploadResumableArtifact(ctx, state.Credentials.Bearer, state.Manifest, bytes.NewReader(data))
		if err != nil || !status.Sealed || status.Received != int64(len(data)) || status.SHA256 != digest(data) {
			t.Fatalf("same-job resume: %+v %v", status, err)
		}
		result, err := json.Marshal(ResumableJobResult{DeviceID: state.Credentials.Device.ID, LocalResult: status, Location: "coordinator_sealed", State: StateSucceeded, PayloadSHA256: state.PayloadSHA256})
		if err != nil {
			t.Fatal(err)
		}
		finished, err := client.Finish(ctx, state.Credentials.Bearer, FinishRequest{JobID: state.Lease.Job.ID, Fence: state.Lease.Fence, PayloadSHA256: state.PayloadSHA256, State: StateSucceeded, Result: result})
		if err != nil || finished.State != StateSucceeded || finished.OwnerID != state.Credentials.Device.ID {
			t.Fatalf("same-job finish: %+v %v", finished, err)
		}

	case "cancel-wait":
		prior := readLocalE2EState(t, statePath)
		attemptID, err := NewAttemptID()
		if err != nil {
			t.Fatal(err)
		}
		lease, err := client.Claim(ctx, prior.Credentials.Bearer, ClaimRequest{AttemptID: attemptID, Resumable: true})
		if err != nil || lease == nil || lease.Job.ID != os.Getenv("VOD_REMOTE_LOCAL_E2E_JOB") {
			t.Fatalf("cancel fixture claim: job_match=%t err=%v", lease != nil && lease.Job.ID == os.Getenv("VOD_REMOTE_LOCAL_E2E_JOB"), err)
		}
		manifest := beginRequest(ArtifactLease{JobID: lease.Job.ID, Fence: lease.Fence, PayloadSHA256: lease.Job.PayloadSHA256}, data)
		if _, err = client.BeginResumableArtifact(ctx, prior.Credentials.Bearer, manifest); err != nil {
			t.Fatal(err)
		}
		if _, err = client.AppendResumableArtifact(ctx, prior.Credentials.Bearer, resumableAppendFixture(manifest.ArtifactLease, 0, data[:ResumableChunkBytes])); err != nil {
			t.Fatal(err)
		}
		payloadSHA, err := ResumablePayloadSHA256(lease.Job.Payload)
		if err != nil {
			t.Fatal(err)
		}
		q := ResumableRecoveryRequest{JobID: lease.Job.ID, Scope: lease.Job.Scope, DeviceID: prior.Credentials.Device.ID, PayloadSHA256: payloadSHA, SHA256: manifest.SHA256, Size: manifest.Size, LocalSourceVerified: true}
		fmt.Fprintln(os.Stdout, "READY")
		if _, err = bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
			t.Fatalf("await cancellation signal: %v", err)
		}
		if _, err = client.AppendResumableArtifact(ctx, prior.Credentials.Bearer, resumableAppendFixture(manifest.ArtifactLease, ResumableChunkBytes, data[ResumableChunkBytes:2*ResumableChunkBytes])); !errors.Is(err, ErrConflict) {
			t.Fatalf("append after cancellation = %v, want ErrConflict", err)
		}
		if _, err = client.Finish(ctx, prior.Credentials.Bearer, FinishRequest{JobID: lease.Job.ID, Fence: lease.Fence, PayloadSHA256: lease.Job.PayloadSHA256, State: StateSucceeded, Result: json.RawMessage(`{}`)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("finish after cancellation = %v, want ErrConflict", err)
		}
		if _, err = client.RecoverResumableArtifact(ctx, prior.Credentials.Bearer, q); !errors.Is(err, ErrConflict) {
			t.Fatalf("recovery after cancellation = %v, want ErrConflict", err)
		}
		fmt.Fprintln(os.Stdout, "CANCELLED_DENIED")

	case "crash-after-first-ack":
		prior := readLocalE2EState(t, statePath)
		attemptID, err := NewAttemptID()
		if err != nil {
			t.Fatal(err)
		}
		lease, err := client.Claim(ctx, prior.Credentials.Bearer, ClaimRequest{AttemptID: attemptID, Resumable: true})
		if err != nil || lease == nil || lease.Job.ID != os.Getenv("VOD_REMOTE_LOCAL_E2E_JOB") {
			t.Fatalf("agent-loss fixture claim: job_match=%t err=%v", lease != nil && lease.Job.ID == os.Getenv("VOD_REMOTE_LOCAL_E2E_JOB"), err)
		}
		manifest := beginRequest(ArtifactLease{JobID: lease.Job.ID, Fence: lease.Fence, PayloadSHA256: lease.Job.PayloadSHA256}, data)
		payloadSHA, err := ResumablePayloadSHA256(lease.Job.Payload)
		if err != nil {
			t.Fatal(err)
		}
		state := localE2EAgentState{Credentials: prior.Credentials, Lease: *lease, Manifest: manifest, AttemptID: attemptID, PayloadSHA256: payloadSHA}
		writeLocalE2EState(t, statePath, state)
		if _, err = client.BeginResumableArtifact(ctx, state.Credentials.Bearer, state.Manifest); err != nil {
			t.Fatal(err)
		}
		if _, err = client.AppendResumableArtifact(ctx, state.Credentials.Bearer, resumableAppendFixture(state.Manifest.ArtifactLease, 0, data[:ResumableChunkBytes])); err != nil {
			t.Fatal(err)
		}
		os.Exit(73) // deterministic process crash after a durable chunk receipt

	case "recover":
		state := readLocalE2EState(t, statePath)
		q := ResumableRecoveryRequest{JobID: state.Lease.Job.ID, Scope: state.Lease.Job.Scope, DeviceID: state.Credentials.Device.ID, PayloadSHA256: state.PayloadSHA256, SHA256: state.Manifest.SHA256, Size: state.Manifest.Size, LocalSourceVerified: true}
		recovered, err := client.RecoverResumableArtifact(ctx, state.Credentials.Bearer, q)
		if err != nil || recovered.Lease.Job.ID != state.Lease.Job.ID || recovered.Lease.Job.OwnerID != state.Credentials.Device.ID || recovered.Lease.Fence == state.Lease.Fence {
			t.Fatalf("explicit same-device recovery: job_match=%t owner_match=%t fence_rotated=%t err=%v", recovered.Lease.Job.ID == state.Lease.Job.ID, recovered.Lease.Job.OwnerID == state.Credentials.Device.ID, recovered.Lease.Fence != state.Lease.Fence, err)
		}
		state.Lease = recovered.Lease
		state.Manifest.Fence = recovered.Lease.Fence
		writeLocalE2EState(t, statePath, state)
		status, err := client.UploadResumableArtifact(ctx, state.Credentials.Bearer, state.Manifest, bytes.NewReader(data))
		if err != nil || !status.Sealed || status.Received != int64(len(data)) || status.SHA256 != digest(data) {
			t.Fatalf("upload after explicit recovery: %+v %v", status, err)
		}
		result, err := json.Marshal(ResumableJobResult{DeviceID: state.Credentials.Device.ID, LocalResult: status, Location: "coordinator_sealed", State: StateSucceeded, PayloadSHA256: state.PayloadSHA256})
		if err != nil {
			t.Fatal(err)
		}
		finished, err := client.Finish(ctx, state.Credentials.Bearer, FinishRequest{JobID: state.Lease.Job.ID, Fence: state.Lease.Fence, PayloadSHA256: state.PayloadSHA256, State: StateSucceeded, Result: result})
		if err != nil || finished.State != StateSucceeded || finished.OwnerID != state.Credentials.Device.ID {
			t.Fatalf("finish after recovery: %+v %v", finished, err)
		}

	default:
		t.Fatalf("unknown local E2E child mode %q", mode)
	}
}

func localE2EEnqueue(t *testing.T, ctx context.Context, receiver *ResumableArtifacts, key string) Job {
	t.Helper()
	payload := json.RawMessage(fmt.Sprintf(`{"url":"https://example.invalid/local-e2e","name":"local-e2e.bin","authorized":true,"resumable":true,"resumable_max_bytes":%d}`, localE2EFileLimit))
	job, err := receiver.EnqueueAuthorized(ctx, "studio", "media_download", key, payload, localE2EFileLimit)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func startLocalE2EServer(t *testing.T, store *Coordinator, receiver *ResumableArtifacts, failpoints *localE2EFailpoints, certPath string) (*httptest.Server, *Client) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(ProtocolPrefix, store.Handler())
	mux.Handle(ResumableArtifactPrefix, receiver.Handler())
	var handler http.Handler = mux
	if failpoints != nil {
		handler = failpoints.wrap(handler)
	}
	server := httptest.NewTLSServer(handler)
	u, err := url.Parse(server.URL)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	host := u.Hostname()
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			server.Close()
			t.Fatalf("E2E listener is not loopback: %s", server.URL)
		}
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err = os.WriteFile(certPath, certPEM, 0600); err != nil {
		server.Close()
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		server.Close()
		t.Fatal("could not load ephemeral coordinator certificate")
	}
	client, err := NewClient(server.URL, roots)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	return server, client
}

func localE2EChildEnv(cfg localE2EChildConfig) []string {
	return append(os.Environ(),
		localE2EChildProcessEnv+"=1",
		"VOD_REMOTE_LOCAL_E2E_MODE="+cfg.Mode,
		"VOD_REMOTE_LOCAL_E2E_ORIGIN="+cfg.Origin,
		"VOD_REMOTE_LOCAL_E2E_CERT="+cfg.CertPath,
		"VOD_REMOTE_LOCAL_E2E_SOURCE="+cfg.SourcePath,
		"VOD_REMOTE_LOCAL_E2E_STATE="+cfg.StatePath,
		"VOD_REMOTE_LOCAL_E2E_JOB="+cfg.ExpectedJob,
		"VOD_REMOTE_LOCAL_E2E_ENROLLMENT="+cfg.Enrollment,
	)
}

func runLocalE2EChild(t *testing.T, parent context.Context, cfg localE2EChildConfig, wantExit int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRemoteLocalE2EAgentProcess$")
	cmd.Env = localE2EChildEnv(cfg)
	output, err := cmd.CombinedOutput()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	if exitCode != wantExit {
		t.Fatalf("agent subprocess mode %q exit=%d want=%d err=%v output=%s", cfg.Mode, exitCode, wantExit, err, output)
	}
	return string(output)
}

func runLocalE2ECancelChild(t *testing.T, parent context.Context, cfg localE2EChildConfig, cancelCoordinator func() error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRemoteLocalE2EAgentProcess$")
	cmd.Env = localE2EChildEnv(cfg)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 8)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		if scanErr := scanner.Err(); scanErr != nil {
			lines <- "SCANNER_ERROR: " + scanErr.Error()
		}
	}()
	select {
	case line := <-lines:
		if line != "READY" {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("cancel agent did not reach ready state: %q stderr=%s", line, stderr.String())
		}
	case <-ctx.Done():
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("cancel agent did not become ready: %v stderr=%s", ctx.Err(), stderr.String())
	}
	cancelErr := cancelCoordinator()
	if _, err = fmt.Fprintln(stdin, "cancel"); err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("signal cancellation to agent: %v", err)
	}
	_ = stdin.Close()
	if err = cmd.Wait(); err != nil {
		t.Fatalf("cancel agent exit: %v stderr=%s", err, stderr.String())
	}
	<-scanDone
	if cancelErr != nil {
		t.Fatalf("coordinator cancellation failed: %v stderr=%s", cancelErr, stderr.String())
	}
}

func localE2EChildClient(t *testing.T) *Client {
	t.Helper()
	certPEM, err := os.ReadFile(os.Getenv("VOD_REMOTE_LOCAL_E2E_CERT"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		t.Fatal("agent could not load coordinator certificate")
	}
	client, err := NewClient(os.Getenv("VOD_REMOTE_LOCAL_E2E_ORIGIN"), roots)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func readLocalE2EState(t *testing.T, path string) localE2EAgentState {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state localE2EAgentState
	if err = json.Unmarshal(raw, &state); err != nil || !validToken(state.Credentials.Bearer) || !validToken(state.Credentials.Device.ID) || !validToken(state.Lease.Fence) || !validToken(state.Lease.Job.ID) {
		t.Fatalf("invalid local agent state: %v", err)
	}
	return state
}

func writeLocalE2EState(t *testing.T, path string, state localE2EAgentState) {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if n, writeErr := f.Write(raw); writeErr != nil || n != len(raw) {
		_ = f.Close()
		t.Fatalf("write local agent state: bytes=%d/%d err=%v", n, len(raw), writeErr)
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertLocalE2EDurableIdentity(t *testing.T, ctx context.Context, store *Coordinator, state localE2EAgentState, wantState string) {
	t.Helper()
	job, err := store.Get(ctx, state.Lease.Job.ID)
	if err != nil || job.State != wantState || job.OwnerID != state.Credentials.Device.ID || job.Scope != state.Credentials.Device.Scope {
		t.Fatalf("durable job identity: %+v %v, want state=%s owner=%s", job, err, wantState, state.Credentials.Device.ID)
	}
	var owner, currentState string
	var fenceHash []byte
	var leaseUntil int64
	if err = store.db.QueryRowContext(ctx, "SELECT owner_id,state,fence_hash,lease_until_ms FROM remote_jobs WHERE id=?", state.Lease.Job.ID).Scan(&owner, &currentState, &fenceHash, &leaseUntil); err != nil {
		t.Fatal(err)
	}
	if owner != state.Credentials.Device.ID || currentState != wantState || !bytes.Equal(fenceHash, hashToken(state.Lease.Fence)) || leaseUntil != state.Lease.Job.LeaseUntilMS {
		t.Fatalf("durable owner/fence/lease mismatch: owner=%s state=%s lease_until=%d", owner, currentState, leaseUntil)
	}
}

func localE2EPublishAndVerify(t *testing.T, ctx context.Context, receiver *ResumableArtifacts, root, publishDir, scope, jobID string, data []byte, proof ResumableArtifactStatus) {
	t.Helper()
	final := filepath.Join(publishDir, jobID+".artifact")
	sentinel := []byte("preserve-existing-file")
	if err := os.WriteFile(final, sentinel, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.Publish(ctx, scope, jobID, publishDir); !errors.Is(err, ErrConflict) {
		t.Fatalf("publication overwrote an existing file: %v", err)
	}
	got, err := os.ReadFile(final)
	if err != nil || !bytes.Equal(got, sentinel) {
		t.Fatalf("existing destination changed: %q %v", got, err)
	}
	if err = os.Remove(final); err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(root, "publish-link-target-"+jobID[:8])
	linkDir := filepath.Join(root, "publish-link-"+jobID[:8])
	if err = os.Mkdir(targetDir, 0700); err != nil {
		t.Fatal(err)
	}
	if linkErr := localE2EMakeDirectoryLink(linkDir, targetDir); linkErr == nil {
		if _, publishErr := receiver.Publish(ctx, scope, jobID, linkDir); publishErr == nil {
			t.Fatal("publication accepted a symlink/junction destination")
		}
		entries, readErr := os.ReadDir(targetDir)
		if readErr != nil || len(entries) != 0 {
			t.Fatalf("symlink/junction target was modified: %v %v", entries, readErr)
		}
	} else {
		t.Logf("symlink/junction publication subcase unavailable: %v", linkErr)
	}

	published, err := receiver.Publish(ctx, scope, jobID, publishDir)
	if err != nil || published != proof {
		t.Fatalf("sealed publication: %+v %v", published, err)
	}
	info, err := os.Lstat(final)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
		t.Fatalf("published file is not a regular exact-size file: %+v %v", info, err)
	}
	got, err = os.ReadFile(final)
	if err != nil || !bytes.Equal(got, data) || digest(got) != proof.SHA256 {
		t.Fatalf("published bytes/digest mismatch: bytes=%d err=%v", len(got), err)
	}
	again, err := receiver.Publish(ctx, scope, jobID, publishDir)
	if err != nil || again != proof {
		t.Fatalf("idempotent publication: %+v %v", again, err)
	}
}

func localE2EMakeDirectoryLink(link, target string) error {
	if err := os.Symlink(target, link); err == nil {
		return nil
	} else if runtime.GOOS == "windows" {
		output, junctionErr := exec.Command("cmd.exe", "/c", "mklink", "/J", link, target).CombinedOutput()
		if junctionErr == nil {
			return nil
		}
		return fmt.Errorf("symlink: %v; junction: %v (%s)", err, junctionErr, strings.TrimSpace(string(output)))
	} else {
		return err
	}
}

func localE2ETreeBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func equalLocalE2EOffsets(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
