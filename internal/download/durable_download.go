package download

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

func (s *durableState) requireExisting() error {
	if s.req.RequireCheckpoint && (s.state == CheckpointAbsent || s.state == CheckpointPartial && s.cp.Committed == 0) {
		return ErrCheckpoint
	}
	return nil
}

// A freshly created, entirely empty checkpoint has no downloaded evidence.
// If initial reservation/probe fails, remove only that invocation's own files.
// A persistent lock is never unlinked (otherwise another process may race it).
func (s *durableState) discardNewEmpty() {
	if s.file == nil || s.cp.Committed != 0 || s.cp.Complete || !sameOpened(s.part, s.file) {
		return
	}
	st, err := s.file.Stat()
	if err != nil || st.Size() != 0 {
		return
	}
	_ = s.file.Close()
	s.file = nil
	if err = os.Remove(s.part); err != nil {
		return
	}
	_ = os.Remove(s.metadata)
	_ = syncCheckpointDir(filepath.Dir(s.metadata))
}

func (s *durableState) transfer(ctx context.Context) *transfer {
	return &transfer{ctx: ctx, writer: io.MultiWriter(s.file, s.hash), max: s.req.MaxBytes, rate: downloadRate(s.req), total: s.cp.Committed, buf: make([]byte, bufferSize), checkSpace: s.req.CheckSpace}
}

func preserveOnFailure(ctx context.Context, s *durableState, err error) error {
	// A cancellation can arrive after useful bytes were verified. Persist only
	// the already constructed record, with a bounded detached context; no
	// provider requests or final publication continue after cancellation.
	_, transient := RetryDelay(err)
	if !transient && !transferbudget.IsBlocked(err) && !errors.Is(err, ErrSpace) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if s.cp.Committed <= 0 {
		return err
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if e := s.save(saveCtx); e != nil {
		// Old durable checkpoint still describes the safe prefix. A reserve
		// denial or uncertain settlement must not be converted into a disk
		// wait (even if the attempted checkpoint flush ran out of space).
		if transferbudget.IsBlocked(err) {
			return errors.Join(err, ErrCheckpoint, e)
		}
		if errors.Is(e, ErrSpace) || errors.Is(err, ErrSpace) {
			return ErrSpace
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return ErrCheckpoint
	}
	return err
}

func directClient(req Request, transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		next.Header.Del("Referer")
		if len(via) > maxRedirects || via[0].Header.Get("Range") != "" {
			return ErrResponse
		}
		_, err := validateURL(next.URL.String(), req.AllowQuery)
		return err
	}}
}

func directResponse(req Request, source *url.URL, resp *http.Response) (directEvidence, *url.URL, string, error) {
	var zero directEvidence
	if resp.StatusCode != http.StatusOK || len(resp.Header.Values("Content-Range")) != 0 || !identityEncoding(resp) || !completeResponse(resp) {
		return zero, nil, "", ErrResponse
	}
	if resp.ContentLength == 0 {
		return zero, nil, "", ErrUnsupportedMedia
	}
	if resp.ContentLength > req.MaxBytes {
		return zero, nil, "", ErrTooLarge
	}
	kind, err := videoContentType(resp)
	if err != nil || !validContentType(kind) {
		return zero, nil, "", ErrUnsupportedMedia
	}
	final := source
	if resp.Request != nil && resp.Request.URL != nil {
		final = resp.Request.URL
	}
	if _, err = validateURL(final.String(), req.AllowQuery); err != nil {
		return zero, nil, "", err
	}
	validator := rangeValidator(resp.Header)
	proof := directEvidence{Final: digestStrings(final.String()), Expected: resp.ContentLength, ContentType: kind}
	if validator != "" {
		proof.Validator = digestStrings(validator)
	}
	return proof, final, validator, nil
}

func downloadDurable(ctx context.Context, req Request, source *url.URL, transport http.RoundTripper) (_ Result, retErr error) {
	var zero Result
	s, err := loadState(ctx, req, false, false)
	if err != nil {
		return zero, err
	}
	defer s.close()
	if err = s.requireExisting(); err != nil {
		return zero, err
	}
	if s.state == CheckpointPublished {
		return zero, ErrDestination
	}
	if s.state == CheckpointReady {
		if err = s.publish(ctx); err != nil {
			return zero, err
		}
		return s.cp.Result, nil
	}
	resuming := s.state == CheckpointPartial
	client := directClient(req, transport)
	resp, err := get(ctx, client, source, "", "")
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()
	proof, final, validator, err := directResponse(req, source, resp)
	if err != nil {
		if resuming {
			return zero, ErrSourceChanged
		}
		return zero, err
	}
	if resuming {
		if s.cp.Direct == nil || *s.cp.Direct != proof || proof.Validator == "" || proof.Expected <= 0 {
			return zero, ErrSourceChanged
		}
		if s.cp.Committed > 0 {
			// Discover the current final URI afresh; send If-Range only to that
			// exact URI. A changed redirect, validator, length or 200 response
			// cannot append to the previous representation.
			_ = resp.Body.Close()
			resp, err = get(ctx, client, final, fmt.Sprintf("bytes=%d-", s.cp.Committed), validator)
			if err != nil {
				return zero, err
			}
			defer resp.Body.Close()
			kind, typeErr := videoContentType(resp)
			if resp.StatusCode != http.StatusPartialContent || len(resp.Header.Values("Content-Range")) != 1 || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", s.cp.Committed, proof.Expected-1, proof.Expected) || rangeValidator(resp.Header) != validator || resp.ContentLength != proof.Expected-s.cp.Committed || !identityEncoding(resp) || !completeResponse(resp) || typeErr != nil || kind != proof.ContentType || resp.Request != nil && resp.Request.URL != nil && digestStrings(resp.Request.URL.String()) != proof.Final {
				return zero, ErrSourceChanged
			}
		}
		if err = s.resumeWrites(); err != nil {
			return zero, err
		}
	} else {
		s.cp.Direct = &proof
		if err = s.initialize(ctx); err != nil {
			return zero, err
		}
		defer func() {
			if retErr != nil {
				s.discardNewEmpty()
			}
		}()
	}
	stream := s.transfer(ctx)
	lastSaved := s.cp.Committed
	resumable := proof.Validator != "" && proof.Expected > 0
	stream.afterWrite = func() error {
		if resumable && stream.total < proof.Expected && stream.total-lastSaved >= checkpointInterval {
			if err := s.commit(ctx, stream.total); err != nil {
				return err
			}
			lastSaved = stream.total
		}
		return nil
	}
	failTransfer := func(err error) (Result, error) {
		_, retry := RetryDelay(err)
		// A clean, zero-byte attempt may be retried only with proven source
		// identity; an unvalidated prefix is never promoted into a checkpoint.
		if retry && !resumable {
			return zero, ErrSourceChanged
		}
		if resumable && stream.total > lastSaved && stream.total < proof.Expected && (retry || transferbudget.IsBlocked(err) || errors.Is(err, ErrSpace) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			s.cp.Committed = stream.total
			s.cp.PrefixSHA256 = hex.EncodeToString(s.hash.Sum(nil))
			return zero, preserveOnFailure(ctx, s, err)
		}
		return zero, err
	}
	var interrupted bool
	if stream.total == 0 {
		probeSize := min(int64(512), req.MaxBytes)
		if proof.Expected >= 0 {
			probeSize = min(probeSize, proof.Expected)
		}
		n, probeErr := readProbe(resp.Body, stream.buf[:int(probeSize)])
		if transferbudget.IsBlocked(probeErr) {
			return failTransfer(probeErr)
		}
		if !videoSignature(stream.buf[:n]) {
			if e := ctx.Err(); e != nil {
				return zero, e
			}
			if n == 0 && probeErr != nil && probeErr != io.EOF {
				return failTransfer(interruptedTransfer())
			}
			return zero, ErrUnsupportedMedia
		}
		if err = stream.write(stream.buf[:n]); err != nil {
			return failTransfer(err)
		}
		if probeErr == nil {
			interrupted, err = stream.copy(resp.Body, proof.Expected)
		} else if probeErr == io.EOF {
			interrupted = proof.Expected >= 0 && stream.total != proof.Expected
		} else {
			interrupted = true
		}
	} else {
		interrupted, err = stream.copy(resp.Body, proof.Expected)
	}
	if err != nil {
		return failTransfer(err)
	}
	if err = ctx.Err(); err != nil {
		return failTransfer(err)
	}
	if interrupted || proof.Expected >= 0 && stream.total != proof.Expected {
		return failTransfer(interruptedTransfer())
	}
	if stream.total <= 0 {
		return zero, ErrUnsupportedMedia
	}
	s.cp.Complete = true
	s.cp.Result = Result{Bytes: stream.total, ContentType: proof.ContentType, SHA256: hex.EncodeToString(s.hash.Sum(nil))}
	if err = s.commit(ctx, stream.total); err != nil {
		return zero, err
	}
	if err = s.publish(ctx); err != nil {
		return zero, err
	}
	return s.cp.Result, nil
}

func hlsManifest(ctx context.Context, req Request, client *http.Client, source *url.URL) (hlsPlaylist, hlsVariant, string, error) {
	var selected hlsVariant
	first, err := fetchPlaylist(ctx, client, source, source)
	if err != nil {
		return hlsPlaylist{}, selected, "", err
	}
	media := first
	chosen := ""
	if len(first.variants) != 0 {
		selected, err = selectHeight(first.variants, req.QualityHeight)
		if err != nil {
			return hlsPlaylist{}, selected, "", err
		}
		chosen = selected.uri.String()
		media, err = fetchPlaylist(ctx, client, selected.uri, source)
		if err != nil {
			return hlsPlaylist{}, selected, "", err
		}
		if len(media.variants) != 0 {
			return hlsPlaylist{}, selected, "", ErrUnsupportedHLS
		}
	} else if req.QualityHeight != 0 {
		return hlsPlaylist{}, selected, "", ErrQualityUnavailable
	}
	if len(media.segments) == 0 {
		return hlsPlaylist{}, selected, "", ErrUnsupportedHLS
	}
	if int64(len(media.segments)) > req.MaxBytes/tsPacketSize {
		return hlsPlaylist{}, selected, "", ErrTooLarge
	}
	return media, selected, digestStrings(first.fingerprint, chosen, media.fingerprint), nil
}

func existingSourceError(err error) error {
	if _, ok := RetryDelay(err); ok {
		return err
	}
	if transferbudget.IsBlocked(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrSpace) || errors.Is(err, ErrIO) {
		return err
	}
	return ErrSourceChanged
}

func downloadHLSDurable(ctx context.Context, req Request, source *url.URL, transport http.RoundTripper) (_ HLSResult, retErr error) {
	var zero HLSResult
	s, err := loadState(ctx, req, true, false)
	if err != nil {
		return zero, err
	}
	defer s.close()
	if err = s.requireExisting(); err != nil {
		return zero, err
	}
	if s.state == CheckpointPublished {
		return zero, ErrDestination
	}
	if s.state == CheckpointReady {
		if err = s.publish(ctx); err != nil {
			return zero, err
		}
		return s.cp.HLS, nil
	}
	resuming := s.state == CheckpointPartial
	client := hlsClient(source, transport)
	media, selected, manifest, err := hlsManifest(ctx, req, client, source)
	if err != nil {
		if resuming {
			err = existingSourceError(err)
		}
		return zero, err
	}
	seen := make(map[string]bool, len(media.segments))
	if resuming {
		if s.cp.Manifest != manifest || s.cp.SegmentCount != len(media.segments) {
			return zero, ErrSourceChanged
		}
		// Check the ordered URI and exact local bytes for every completed
		// segment, then revalidate its remote representation. Strong ETag +
		// known length avoids downloading the body; otherwise hash the body
		// in bounded memory without touching the already committed disk bytes.
		verify := &transfer{ctx: ctx, writer: io.Discard, rate: downloadRate(req), buf: make([]byte, bufferSize)}
		for i, proof := range s.cp.Segments {
			if proof.URI != digestStrings(media.segments[i].String()) {
				return zero, ErrSourceChanged
			}
			verify.total = 0
			verify.max = proof.Bytes
			if err = fetchTSSegmentEvidence(ctx, client, media.segments[i], source, verify, seen, nil, &proof); err != nil {
				return zero, existingSourceError(err)
			}
		}
		if err = s.resumeWrites(); err != nil {
			return zero, err
		}
	} else {
		s.cp.Manifest = manifest
		s.cp.SegmentCount = len(media.segments)
		if err = s.initialize(ctx); err != nil {
			return zero, err
		}
		defer func() {
			if retErr != nil {
				s.discardNewEmpty()
			}
		}()
	}
	stream := s.transfer(ctx)
	lastSaved := s.cp.Committed
	lastSegments := len(s.cp.Segments)
	for _, segment := range media.segments[len(s.cp.Segments):] {
		var proof segmentEvidence
		if err = fetchTSSegmentEvidence(ctx, client, segment, source, stream, seen, &proof, nil); err != nil {
			// Never commit a partially received segment, even if its packets
			// were individually valid. The record still covers only completed
			// ordered segments and the uncommitted tail is discarded on resume.
			if len(s.cp.Segments) > lastSegments {
				err = preserveOnFailure(ctx, s, err)
			}
			return zero, err
		}
		s.cp.Segments = append(s.cp.Segments, proof)
		s.cp.Committed = stream.total
		s.cp.PrefixSHA256 = hex.EncodeToString(s.hash.Sum(nil))
		if len(s.cp.Segments) < s.cp.SegmentCount && (stream.total-lastSaved >= checkpointInterval || len(s.cp.Segments)-lastSegments >= 32) {
			if err = s.save(ctx); err != nil {
				return zero, err
			}
			lastSaved = s.cp.Committed
			lastSegments = len(s.cp.Segments)
		}
	}
	if err = ctx.Err(); err != nil {
		return zero, preserveOnFailure(ctx, s, err)
	}
	s.cp.Complete = true
	s.cp.Result = Result{Bytes: stream.total, ContentType: "video/mp2t", SHA256: hex.EncodeToString(s.hash.Sum(nil))}
	s.cp.HLS = HLSResult{Result: s.cp.Result, Width: selected.width, Height: selected.height, FPS: selected.fps, Bandwidth: selected.bandwidth, DurationMS: (media.duration.Nanoseconds() + int64(time.Millisecond)/2) / int64(time.Millisecond), Segments: len(media.segments)}
	if err = s.save(ctx); err != nil {
		return zero, err
	}
	if err = s.publish(ctx); err != nil {
		return zero, err
	}
	return s.cp.HLS, nil
}
