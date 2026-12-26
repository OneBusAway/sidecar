package alertpush

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/errreport"
	"github.com/OneBusAway/sidecar/internal/push"
	"github.com/OneBusAway/sidecar/internal/pushreg"
)

// Waker is the one method the admin API needs from the Dispatcher: a
// non-blocking nudge so an enqueued push starts now rather than at the
// next tick (design spec §2.6).
type Waker interface {
	Wake()
}

// Dispatcher performs alert push fan-out (spec §4, §12 row 3): it claims
// queued (and stuck) pushes, pages each audience by registration id, groups
// every page by (platform, normalized locale, APNs environment), sends one
// gorush batch per group, and commits progress one page at a time so a
// crash resumes at the last committed cursor.
type Dispatcher struct {
	Repo     Repository
	Alerts   alerts.Repository
	PushRegs pushreg.Repository
	// Sender may be nil (no push transport configured): claimed pushes are
	// failed immediately with an explanatory last_error rather than left
	// queued forever, because the CLI can enqueue without a server.
	Sender push.BatchSender
	// Deliveries records one row per device per batch for the admin
	// console. Nil records nothing; a recording failure never affects the
	// send (deliveries.Recorder).
	Deliveries *deliveries.Recorder
	Now        func() time.Time
	Logger     *slog.Logger

	once sync.Once
	wake chan struct{}

	// adopted flips true once the first Claim succeeds; see RunOnce.
	adopted atomic.Bool
}

func (d *Dispatcher) wakeCh() chan struct{} {
	d.once.Do(func() { d.wake = make(chan struct{}, 1) })
	return d.wake
}

// Wake asks the loop to run a cycle now. Never blocks; a pending wake is
// coalesced with any already queued.
func (d *Dispatcher) Wake() {
	select {
	case d.wakeCh() <- struct{}{}:
	default:
	}
}

// WakeC is the channel Wake signals on, for the lease.Runner that drives
// RunOnce (cmd/sidecar hands it over as the loop's Wake).
func (d *Dispatcher) WakeC() <-chan struct{} {
	return d.wakeCh()
}

// RunOnce claims every push that is due and sends each in turn. Exported
// so tests drive cycles without a ticker.
//
// The FIRST successful Claim cycle after construction adopts every sending
// row outright rather than only those idle for StuckAfter (design spec §2.6).
// A deploy is a SIGTERM, not a crash: the previous process stopped between
// pages and left its in-flight rows sending with a fresh updated_at, so
// waiting out the stuck clock would stall the send for 15 minutes. Only a
// crash leaves a stale updated_at, which the later cycles' now-StuckAfter
// window is for. Adoption is safe enough because the lease.Runner keeps at
// most one live holder per loop: sending rows seen on a first cycle are
// almost certainly the previous holder's. The residual case -- a peer's
// cycle outliving the lease TTL -- is the at-least-once duplicate spec §12
// accepts.
func (d *Dispatcher) RunOnce(ctx context.Context) {
	now := d.Now()
	stuckBefore := now.Add(-StuckAfter)
	// Claim's window is exclusive (updated_at < stuckBefore) over whole
	// epoch seconds, so adopting a row stamped in this very second -- the
	// process that died a moment ago -- needs one second of slack.
	adopting := !d.adopted.Load()
	if adopting {
		stuckBefore = now.Add(time.Second)
	}
	claimed, err := d.Repo.Claim(ctx, now, stuckBefore)
	if err != nil {
		d.Logger.Log(ctx, errreport.CancelLevel(ctx, err), "alertpush: claim", "err", err)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if adopting {
		d.adopted.Store(true)
	}
	for _, p := range claimed {
		if ctx.Err() != nil {
			return
		}
		d.send(ctx, p)
	}
}

// send runs one push from its current cursor to the end of its audience.
func (d *Dispatcher) send(ctx context.Context, p Push) {
	if ctx.Err() != nil {
		return
	}
	log := d.Logger.With("push_id", p.ID, "alert_id", p.AlertID, "region_id", p.RegionID)

	if d.Sender == nil {
		d.complete(ctx, log, p.ID, StatusFailed, "no push transport configured (--gorush-url/SIDECAR_GORUSH_URL)")
		return
	}

	// The alert re-check happens once, here at claim time, not per page: an
	// alert unpublished mid-send still reaches the remainder of the audience
	// (design spec §2.6).
	a, err := d.Alerts.Get(ctx, p.AlertID)
	if errreport.IsCancel(ctx, err) {
		log.Warn("alertpush: load alert canceled", "err", err)
		return
	}
	if ctx.Err() != nil {
		return
	}
	switch {
	case errors.Is(err, alerts.ErrNotFound):
		d.complete(ctx, log, p.ID, StatusCanceled, "alert deleted before send")
		return
	case err != nil:
		d.recordAttempt(ctx, log, p.ID, fmt.Errorf("load alert: %w", err))
		return
	case !a.Published:
		d.complete(ctx, log, p.ID, StatusCanceled, "alert unpublished before send")
		return
	}

	testOnly := p.Audience == AudienceTest
	if p.DeviceCount == 0 {
		count, err := d.PushRegs.CountAudience(ctx, p.RegionID, testOnly)
		if err != nil {
			if errreport.IsCancel(ctx, err) {
				log.Warn("alertpush: count audience canceled", "err", err)
				return
			}
			if ctx.Err() != nil {
				return
			}
			d.recordAttempt(ctx, log, p.ID, fmt.Errorf("count audience: %w", err))
			return
		}
		if ctx.Err() != nil {
			return
		}
		if setErr := d.Repo.SetDeviceCount(ctx, p.ID, count.Total, d.Now()); setErr != nil {
			if errreport.IsCancel(ctx, setErr) {
				log.Warn("alertpush: set device count canceled", "err", setErr)
				return
			}
			if ctx.Err() != nil {
				return
			}
			// A store write failure counts as an attempt, like a transport
			// one: a store that never accepts this write would otherwise
			// restart the same send on every reclaim forever (spec §2.6).
			d.recordAttempt(ctx, log, p.ID, setErr)
			return
		}
	}

	catalog := p.Messages.Catalog()
	cursor := p.BatchCursor
	for {
		if ctx.Err() != nil {
			return
		}
		page, listErr := d.PushRegs.ListAudience(ctx, p.RegionID, testOnly, cursor, BatchSize)
		if listErr != nil {
			if errreport.IsCancel(ctx, listErr) {
				log.Warn("alertpush: list audience canceled", "err", listErr)
				return
			}
			if ctx.Err() != nil {
				return
			}
			d.recordAttempt(ctx, log, p.ID, fmt.Errorf("list audience: %w", listErr))
			return
		}
		if ctx.Err() != nil {
			return
		}
		if len(page) == 0 {
			break
		}
		submitted, sendErr := d.sendPage(ctx, log, p, page, catalog)
		if sendErr != nil {
			if errreport.IsCancel(ctx, sendErr) {
				log.Warn("alertpush: send canceled", "err", sendErr)
				return
			}
			if ctx.Err() != nil {
				return
			}
			d.recordAttempt(ctx, log, p.ID, sendErr)
			return
		}
		if ctx.Err() != nil {
			return
		}
		last := page[len(page)-1].ID
		ok, advErr := d.Repo.AdvanceCursor(ctx, p.ID, cursor, last, submitted, d.Now())
		if advErr != nil {
			if errreport.IsCancel(ctx, advErr) {
				log.Warn("alertpush: advance cursor canceled", "from_cursor", cursor, "to_cursor", last, "err", advErr)
				return
			}
			if ctx.Err() != nil {
				return
			}
			// The page went out but its progress did not land, so the next
			// reclaim re-sends it. Count it as an attempt so MaxAttempts
			// bounds those duplicates instead of letting a write-failing
			// store re-send this page every StuckAfter forever (spec §2.6).
			d.recordAttempt(ctx, log.With("from_cursor", cursor, "to_cursor", last), p.ID, advErr)
			return
		}
		if !ok {
			log.Info("alertpush: push no longer ours (advanced elsewhere or canceled); yielding")
			return
		}
		cursor = last
	}
	if ctx.Err() != nil {
		return
	}
	d.complete(ctx, log, p.ID, StatusSent, "")
}

// groupKey is one gorush batch's identity within a page (spec §4).
type groupKey struct {
	platform push.Platform
	locale   string
	sandbox  bool
}

// sendPage sends one audience page as one batch per (platform, locale,
// sandbox) group and returns how many tokens gorush accepted. A transport
// error aborts the page; groups already sent in it are re-sent on resume
// (a bounded duplicate, design spec §2.6). The error is returned undecorated
// because it is stored verbatim as the operator-visible last_error.
func (d *Dispatcher) sendPage(ctx context.Context, log *slog.Logger, p Push, page []pushreg.Registration, catalog []string) (int64, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	groups := make(map[groupKey][]string)
	var order []groupKey // deterministic send order for logs and tests
	for _, reg := range page {
		platform := push.PlatformIOS
		if reg.OperatingSystem == pushreg.OSAndroid {
			platform = push.PlatformAndroid
		}
		// apns_sandbox is normalized to false off iOS: registration writes
		// it for every platform, and honoring it on Android would split one
		// FCM batch into two identical calls (design spec §2.6).
		k := groupKey{
			platform: platform,
			locale:   pushreg.NormalizeLocale(reg.Locale, catalog),
			sandbox:  reg.APNSSandbox && platform == push.PlatformIOS,
		}
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], reg.Token)
	}

	var submitted int64
	notifID := NotifID(p.ID)
	for _, k := range order {
		if ctx.Err() != nil {
			return submitted, ctx.Err()
		}
		tokens := groups[k]
		msg := p.Messages.For(k.locale)
		d.recordBatch(p, k, tokens)
		res, err := d.Sender.SendBatch(ctx, push.Notification{
			Tokens: tokens, Platform: k.platform, Sandbox: k.sandbox,
			Title: msg.Title, Message: msg.Body,
		}, notifID)
		if err != nil {
			d.Deliveries.MarkAlert(p.ID, BatchOutcomes(tokens, res, err))
			return submitted, err
		}
		failures := resolveBatchFailures(tokens, res)
		d.Deliveries.MarkAlert(p.ID, failureOutcomes(failures))
		if ctx.Err() != nil {
			return submitted, ctx.Err()
		}
		for _, f := range failures {
			if ctx.Err() != nil {
				return submitted, ctx.Err()
			}
			// The error names only the push id; RecordFailure never puts a
			// token in its error strings (design spec §2.8).
			if _, recErr := d.Repo.RecordFailure(ctx, p.ID, f.token, f.reason, d.Now()); recErr != nil {
				if errreport.IsCancel(ctx, recErr) || ctx.Err() != nil {
					return submitted, recErr
				}
				log.Warn("alertpush: record inline rejection", "err", recErr)
			}
		}
		submitted += int64(len(tokens) - len(failures))
	}
	return submitted, nil
}

// recordBatch queues one submitted delivery row per token of a batch,
// before the batch goes out, so a bounce gorush reports later always finds
// its row (deliveries.Recorder applies in order). Rows share the batch's
// notif_id, so they carry none; the token hash is what both the outcome
// update and the feedback webhook find them by.
func (d *Dispatcher) recordBatch(p Push, group groupKey, tokens []string) {
	if d.Deliveries == nil {
		return
	}
	plat := deliveries.PlatformIOS
	if group.platform == push.PlatformAndroid {
		plat = deliveries.PlatformAndroid
	}
	environment := d.Deliveries.APNSEnvironmentFor(plat, group.sandbox)
	pushID := p.ID
	rows := make([]deliveries.Delivery, 0, len(tokens))
	for _, tok := range tokens {
		rows = append(rows, deliveries.Delivery{
			RegionID: p.RegionID, Kind: deliveries.KindAlert, Platform: plat, Status: deliveries.StatusSubmitted,
			APNSEnvironment: environment, AlertPushID: &pushID,
			TokenSuffix: deliveries.TokenSuffix(tok), TokenHash: deliveries.TokenHash(tok),
		})
	}
	d.Deliveries.Record(rows...)
}

type resolvedFailure struct {
	token  string
	reason string
}

// resolveBatchFailures maps inline gorush rejections to concrete tokens in the
// sent batch and cleans their failure reasons. Explicit rejections matching a
// batch token keep their own token; masked or unmatched rejections are
// attributed one-for-one to otherwise-unrejected tokens in batch order so both
// push_deliveries and alert_push_failures stay consistent and never collide on
// a masked placeholder string.
func resolveBatchFailures(tokens []string, res push.BatchResult) []resolvedFailure {
	inBatch := make(map[string]bool, len(tokens))
	for _, tok := range tokens {
		inBatch[tok] = true
	}
	var failures []resolvedFailure
	rejected := make(map[string]bool, len(res.Rejected))
	var masked []string
	for _, rej := range res.Rejected {
		switch {
		case push.IsMaskedToken(rej.Token) || !inBatch[rej.Token]:
			masked = append(masked, rej.Reason)
		case !rejected[rej.Token]:
			rejected[rej.Token] = true
			failures = append(failures, resolvedFailure{
				token:  rej.Token,
				reason: CleanFailureReason(rej.Reason),
			})
		}
	}
	for _, tok := range tokens {
		if len(masked) == 0 {
			break
		}
		if rejected[tok] {
			continue
		}
		rejected[tok] = true
		failures = append(failures, resolvedFailure{
			token:  tok,
			reason: CleanFailureReason(masked[0]),
		})
		masked = masked[1:]
	}
	return failures
}

func failureOutcomes(failures []resolvedFailure) []deliveries.TokenOutcome {
	var out []deliveries.TokenOutcome
	for _, f := range failures {
		out = append(out, deliveries.TokenOutcome{Hash: deliveries.TokenHash(f.token), Status: deliveries.StatusFailed, Reason: f.reason})
	}
	return out
}

// BatchOutcomes is what a batch's gorush answer means for each token's
// delivery row: every token errored when the request failed; otherwise a
// rejected token failed with its reason, and the rest stay submitted (and
// are not listed).
//
// A rejection whose token gorush masked (log.hide_token, which production
// must turn off: GORUSH_LOG_HIDE_TOKEN=false) matches no token. Each one
// still marks one not-otherwise-rejected token failed, in batch order, so
// the rows' totals agree with the push's submitted_count (which subtracts
// every rejection) even though the individual devices cannot be named.
func BatchOutcomes(tokens []string, res push.BatchResult, sendErr error) []deliveries.TokenOutcome {
	if sendErr != nil {
		out := make([]deliveries.TokenOutcome, 0, len(tokens))
		for _, tok := range tokens {
			out = append(out, deliveries.TokenOutcome{Hash: deliveries.TokenHash(tok), Status: deliveries.StatusErrored, Reason: sendErr.Error()})
		}
		return out
	}
	return failureOutcomes(resolveBatchFailures(tokens, res))
}

// recordAttempt counts one failed attempt -- a transport error, a store read
// error while loading the alert or audience, or a store write that lost a
// sent page's progress -- and gives up at MaxAttempts (design spec §2.7).
// The push keeps its cursor either way. Counting is best-effort: if the
// counter write fails too (the same broken store, most likely), the attempt
// is only logged, at Error, with whatever context the caller put on log --
// the page's cursor range for a failed cursor commit.
func (d *Dispatcher) recordAttempt(ctx context.Context, log *slog.Logger, id int64, sendErr error) {
	if ctx.Err() != nil {
		return
	}
	attempts, err := d.Repo.RecordAttempt(ctx, id, sendErr.Error(), d.Now())
	if err != nil {
		log.Log(ctx, errreport.CancelLevel(ctx, err), "alertpush: record attempt", "err", err, "attempt_err", sendErr)
		return
	}
	if attempts >= MaxAttempts {
		if ctx.Err() != nil {
			return
		}
		// Always Error, whatever sendErr was: RecordAttempt just succeeded on
		// ctx, so this is not a shutdown, and the push is now failed for good.
		log.Error("alertpush: giving up", "attempts", attempts, "err", sendErr)
		d.complete(ctx, log, id, StatusFailed, sendErr.Error())
		return
	}
	log.Warn("alertpush: send failed; will resume from cursor", "attempts", attempts, "err", sendErr)
}

// complete moves a sending push to a terminal status. A false from
// MarkCompleted means an operator canceled it mid-flight, or another worker
// already finished it: logged, never an error.
func (d *Dispatcher) complete(ctx context.Context, log *slog.Logger, id int64, status Status, lastError string) {
	if ctx.Err() != nil {
		return
	}
	ok, err := d.Repo.MarkCompleted(ctx, id, status, lastError, d.Now())
	if err != nil {
		log.Log(ctx, errreport.CancelLevel(ctx, err), "alertpush: mark completed", "status", status, "err", err)
		return
	}
	if !ok {
		// An operator canceled between the last AdvanceCursor and here, or
		// another worker finished it: the row is no longer ours to move.
		log.Info("alertpush: push no longer sending; completion skipped", "status", status)
		return
	}
	log.Info("alertpush: completed", "status", status)
}
