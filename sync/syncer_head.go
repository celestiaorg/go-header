package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/celestiaorg/go-header"
	"github.com/celestiaorg/go-header/internal/otelattr"
)

// NetworkHeadRequestTimeout is the amount of time the syncer is willing to wait for
// the exchange to request the head of the chain from the network.
var NetworkHeadRequestTimeout = time.Second * 2

// Head returns the most recent network head header.
//
// It will try to get the most recent network head or return the current
// non-expired subjective head as a fallback.
// If the head has changed, it will update the tail with the new head.
func (s *Syncer[H]) Head(ctx context.Context, _ ...header.HeadOption[H]) (head H, err error) {
	ctx, span := tracerSync.Start(ctx, "head")
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
		} else {
			if !head.IsZero() {
				span.AddEvent("head-found", trace.WithAttributes(
					otelattr.Uint64("height", head.Height()),
				))
			}
			span.SetStatus(codes.Ok, "")
		}
		span.End()
	}()

	networkCtx, networkSpan := tracerSync.Start(ctx, "network-head")
	netHead, updated, err := s.networkHead(networkCtx)
	setSpanStatus(networkSpan, err)
	networkSpan.End()
	if err != nil {
		return netHead, fmt.Errorf("network head: %w", err)
	}
	if !updated {
		return netHead, nil
	}

	tailCtx, tailSpan := tracerSync.Start(ctx, "subjective-tail")
	_, err = s.subjectiveTail(tailCtx, netHead)
	setSpanStatus(tailSpan, err)
	tailSpan.End()
	if err != nil {
		return netHead, fmt.Errorf(
			"subjective tail for head %d: %w",
			netHead.Height(),
			err,
		)
	}

	// attempt to set the (potentially) new network head
	// it doesn't matter for the caller setting succeeds or not
	incomingCtx, incomingSpan := tracerSync.Start(ctx, "incoming-network-head")
	incomingErr := s.incomingNetworkHead(incomingCtx, netHead)
	if errors.Is(incomingErr, header.ErrKnownHeader) {
		// networkHead already set netHead locally, so a known header is the expected outcome.
		incomingSpan.AddEvent("head-already-known")
		incomingErr = nil
	}
	setSpanStatus(incomingSpan, incomingErr)
	incomingSpan.End()
	// so return whatever is the current highest head
	localCtx, localSpan := tracerSync.Start(ctx, "local-head")
	head, err = s.localHead(localCtx)
	setSpanStatus(localSpan, err)
	localSpan.End()
	return head, err
}

func setSpanStatus(span trace.Span, err error) {
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return
	}
	span.SetStatus(codes.Ok, "")
}

// networkHead returns subjective head lazily ensuring its recency.
//
// If the subjective head is not recent, it requests a more recent network head. If the request is successful
// and the new head is more recent than the current subjective head, it sets the new head as the local subjective head
// and reports true.
//
// The request is limited with [NetworkHeadRequestTimeout], otherwise the unrecent subjective header is returned.
func (s *Syncer[H]) networkHead(ctx context.Context) (H, bool, error) {
	sbjHead, initialized, err := s.subjectiveHead(ctx)
	if err != nil {
		return sbjHead, false, fmt.Errorf("subjective head: %w", err)
	}
	recent, timeDiff := isRecent(sbjHead, s.Params.blockTime, s.Params.recencyThreshold)
	if recent || initialized {
		return sbjHead, initialized, nil
	}

	s.metrics.outdatedHead(ctx)
	log.Warnw(
		"non recent subjective head",
		"height",
		sbjHead.Height(),
		"non_recent_for",
		timeDiff.String(),
	)
	log.Warnw("attempting to request the most recent network head...")

	// cap the max blocking time for the request call
	ctx, cancel := context.WithTimeout(ctx, NetworkHeadRequestTimeout)
	defer cancel()

	newHead, requested, err := s.head.request(ctx, header.WithTrustedHead[H](sbjHead))
	var verErr *header.VerifyError
	if errors.As(err, &verErr) && verErr.SoftFailure {
		// if we have a soft failure, try to bifurcate
		err = s.incomingNetworkHead(ctx, newHead)
	}
	if requested {
		recordRecencyRequest(ctx, s.metrics, sbjHead, newHead, err)
	}
	if err != nil {
		// if we have a non-expired subjective head, but failed to get a more recent network head
		// still return the current subjective head
		log.Warnw(
			"error requesting the most recent network head, using the current subjective",
			"err",
			err,
			"subjective_height",
			sbjHead.Height(),
		)

		return sbjHead, false, nil
	}
	// still check if even the newly requested head is not recent
	if recent, timeDiff = isRecent(
		newHead,
		s.Params.blockTime,
		s.Params.recencyThreshold,
	); !recent {
		log.Warnw(
			"non recent head from trusted peers",
			"height",
			newHead.Height(),
			"non_recent_for",
			timeDiff.String(),
		)
		log.Error("trusted peers are out of sync")
		s.metrics.trustedPeersOutOufSync(ctx)
	}

	if newHead.Height() <= sbjHead.Height() {
		// nothing new, just return what we have already
		return sbjHead, false, nil
	}
	// set the new head as subjective, skipping expensive verification
	// as it was already verified by the Exchange.
	s.setLocalHead(ctx, newHead)

	log.Infow(
		"successfully requested a more recent network head",
		"height",
		newHead.Height(),
	)
	return newHead, true, nil
}

// subjectiveHead returns the highest known non-expired subjective Head.
//
// If the current subjective head is expired or does not exist,
// it lazily performs automatic subjective (re) initialization by requesting the most recent head from trusted peers.
// Reports true if initialization was performed, false otherwise.
func (s *Syncer[H]) subjectiveHead(ctx context.Context) (H, bool, error) {
	sbjHead, err := s.localHead(ctx)

	switch expired, expiredFor := isExpired(sbjHead, s.Params.trustingPeriod); {
	case expired:
		log.Infow(
			"subjective head expired, reinitializing...",
			"expired_height",
			sbjHead.Height(),
			"expired_for",
			expiredFor.String(),
		)
	case errors.Is(err, header.ErrEmptyStore):
		log.Info("empty store, initializing...")
	case err != nil:
		return sbjHead, false, fmt.Errorf("local head: %w", err)
	default:
		return sbjHead, false, nil
	}

	s.metrics.subjectiveInitialization(ctx)
	newHead, err := s.head.Head(ctx)
	if err != nil {
		return newHead, false, fmt.Errorf("exchange head: %w", err)
	}
	// still check if even the newly requested head is expired
	if expired, expiredFor := isExpired(newHead, s.Params.trustingPeriod); expired {
		// forbid initializing off an expired header
		err := fmt.Errorf(
			"subjective initialization with header(%d) expired for %s",
			newHead.Height(),
			expiredFor.String(),
		)
		log.Error(err)
		log.Error("trusted peers are out of sync")
		s.metrics.trustedPeersOutOufSync(ctx)
		return newHead, false, err
	}

	log.Infow("subjective initialization finished", "height", newHead.Height())
	return newHead, true, nil
}

// localHead reports the current highest locally known head.
func (s *Syncer[H]) localHead(ctx context.Context) (H, error) {
	// Pending can lag behind the store when setLocalHead races with sync.
	pendHead := s.pending.Head()
	head, err := s.store.Head(ctx)
	switch {
	case err != nil && !pendHead.IsZero():
		return pendHead, nil
	case err != nil:
		return head, fmt.Errorf("local store head: %w", err)
	case !pendHead.IsZero() && pendHead.Height() > head.Height():
		return pendHead, nil
	default:
		return head, nil
	}
}

// setLocalHead takes the already validated head and sets it as the new sync target.
func (s *Syncer[H]) setLocalHead(ctx context.Context, netHead H) {
	// TODO(@Wondertan): Right now, we can only store adjacent headers, instead we should:
	//  * Allow storing any valid header here in Store
	//  * Remove ErrNonAdjacent
	//  * Remove writeHead from the canonical store implementation
	err := s.store.Append(ctx, netHead)
	var nonAdj *errNonAdjacent
	if err != nil && !errors.As(err, &nonAdj) {
		// might be a storage error or something else, but we can still try to continue processing netHead
		log.Errorw("storing new network header",
			"height", netHead.Height(),
			"hash", netHead.Hash().String(),
			"err", err)
	}
	s.metrics.newSubjectiveHead(ctx, netHead.Height(), netHead.Time())

	storeHead, err := s.store.Head(ctx)
	if err == nil && storeHead.Height() >= netHead.Height() {
		// A concurrent setLocalHead may have re-added an already synced target.
		s.pending.Prune(storeHead.Height())
		return
	}
	// and if valid, set it as new subjective head
	s.pending.Add(netHead)
	s.wantSync()
	log.Infow("new network head", "height", netHead.Height(), "hash", netHead.Hash())
}

// incomingNetworkHead processes new potential network heads.
// If the header is valid, sets as the new subjective header.
func (s *Syncer[H]) incomingNetworkHead(ctx context.Context, head H) error {
	// ensure there is no racing between network head candidates
	// additionally ensures there is only one bifurcation attempt at a time
	s.incomingMu.Lock()
	defer s.incomingMu.Unlock()

	if err := s.verify(ctx, head); err != nil {
		return err
	}

	s.setLocalHead(ctx, head)
	return nil
}

// verify verifies given network head candidate.
func (s *Syncer[H]) verify(ctx context.Context, newHead H) error {
	// TODO(@Wondertan): This has to be subjective head.
	//  But due to an edge case during subjective init, this might be an expired tail
	//  triggering subjective reinit death loop.
	//  This can and will be fixed with bsync,
	sbjHead, err := s.localHead(ctx)
	if err != nil {
		log.Errorw("getting subjective head during new network head verification", "err", err)
		return err
	}

	err = header.Verify(sbjHead, newHead)
	if err == nil {
		return nil
	}

	var verErr *header.VerifyError
	if errors.As(err, &verErr) && verErr.SoftFailure {
		// bifurcate for soft failures only
		return s.verifyBifurcating(ctx, sbjHead, newHead)
	}

	if errors.Is(err, header.ErrKnownHeader) && bytes.Equal(newHead.Hash(), sbjHead.Hash()) {
		// honest peers may gossip the current head more than once,
		// e.g. with different commit signature sets, so don't punish them for it
		return &header.VerifyError{Reason: err, SoftFailure: true}
	}

	logF := log.Warnw
	if errors.Is(err, header.ErrKnownHeader) {
		logF = log.Debugw
	}
	logF("invalid network header",
		"height_of_invalid", newHead.Height(),
		"hash_of_invalid", newHead.Hash(),
		"height_of_subjective", sbjHead.Height(),
		"hash_of_subjective", sbjHead.Hash(),
		"reason", verErr.Reason)

	return err
}

// verifyBifurcating verifies newHead against subjHead via the interim headers when direct
// verification is impossible.
//
// It tries to find a header (or several headers if necessary) between the newHead and
// the subjectiveHead such that non-adjacent (or in the worst case adjacent) verification
// passes and the networkHead can be verified as a valid sync target against the syncer's
// subjectiveHead.
// A non-nil error is returned when newHead can't be verified or is invalid.
func (s *Syncer[H]) verifyBifurcating(ctx context.Context, subjHead, newHead H) error {
	log.Infow("bifurcation: verifying new head", "height", newHead.Height())
	s.metrics.bifurcation(ctx, newHead.Height(), newHead.Hash().String())

	subjHeight := subjHead.Height()
	diff := newHead.Height() - subjHeight
	for {
		candidateHeight := subjHeight + diff/2

		candidateHeader, err := s.getter.GetByHeight(ctx, candidateHeight)
		if err != nil {
			return fmt.Errorf(
				"bifurcation: getting candidate subjective head (%d): %w",
				candidateHeight,
				err,
			)
		}

		if err := header.Verify(subjHead, candidateHeader); err != nil {
			log.Warnw(
				"bifurcation: candidate subjective head failed",
				"candidate_height",
				candidateHeight,
				"err",
				err,
			)
			var verErr *header.VerifyError
			if errors.As(err, &verErr) && !verErr.SoftFailure {
				return err
			}

			// candidate failed, go deeper in 1st half.
			diff /= 2
			continue
		}

		// candidate was validated properly, update subjHead.
		log.Infow("bifurcation: found new subjective head", "height", candidateHeight)
		subjHead = candidateHeader
		s.setLocalHead(ctx, subjHead)

		err = header.Verify(subjHead, newHead)
		if err == nil {
			log.Infow("bifurcation: confirmed new head", "height", newHead.Height())
			return nil
		}

		// new subjHead failed, go deeper in 2nd half.
		subjHeight = subjHead.Height()
		diff = newHead.Height() - subjHeight
		if diff <= 1 {
			s.metrics.failedBifurcation(ctx, newHead.Height(), newHead.Hash().String())
			log.Warnw("bifurcation: confirmed new head as invalid", "height", newHead.Height())
			return fmt.Errorf("bifurcation: new head failed: %w", err)
		}
	}
}

// isExpired checks if header is expired against trusting period and reports duration it is
// expired for.
func isExpired[H header.Header[H]](header H, period time.Duration) (bool, time.Duration) {
	if header.IsZero() {
		return false, 0
	}

	expirationTime := header.Time().Add(period)
	diff := time.Since(expirationTime)
	return diff > 0, diff
}

// isRecent checks if the given header is close to the tip against the given recency threshold and reports duration
// it is outdated for.
func isRecent[H header.Header[H]](
	header H,
	blockTime, recencyThreshold time.Duration,
) (bool, time.Duration) {
	if recencyThreshold == 0 {
		recencyThreshold = blockTime * 3 // allow some drift by adding additional buffer of 3 blocks
	}

	recencyTime := header.Time().Add(recencyThreshold)
	diff := time.Since(recencyTime)
	return diff <= 0, diff
}
