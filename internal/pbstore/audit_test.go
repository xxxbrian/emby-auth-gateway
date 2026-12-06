package pbstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

func TestAuditQueueBatchesAndCoalescesUnderPressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		batches, release := make(chan []gateway.AuditLog, 2), make(chan struct{})
		var reported auditDrops
		queue := auditQueue{
			write: func(_ context.Context, entries []gateway.AuditLog) error {
				batches <- entries
				if entries[0].Event == "login_success" {
					<-release
					return errors.New("fixture write failure")
				}
				return nil
			},
			report: reported.add,
		}
		queue.enqueue(gateway.AuditLog{Event: "login_success", GatewayUserID: "fixture"})
		<-batches
		denial := gateway.AuditLog{Event: "login_failure", RemoteIP: "192.0.2.1", Path: "/Fixture", Message: "fixture denied", Status: 401}
		variants := []gateway.AuditLog{denial, denial, denial, denial, denial, denial, denial, denial}
		variants[1].RemoteIP = "192.0.2.2"
		variants[2].Event = "path_policy_error"
		variants[3].Status = 500
		variants[4].ErrorKind = "store_unavailable"
		variants[5].Message = "fixture blocked"
		variants[6].GatewayUserID, variants[7].GatewayUserID = "fixture", "fixture"
		for _, entry := range variants {
			queue.enqueue(entry)
		}
		for index := range auditQueueCapacity - len(variants) {
			queue.enqueue(gateway.AuditLog{Event: denial.Event, RemoteIP: denial.RemoteIP, Path: fmt.Sprintf("/Fixture/%d", index)})
		}
		queue.enqueue(denial)
		queue.enqueue(gateway.AuditLog{Event: "overflow"})
		close(release)
		queue.close(t.Context())
		time.Sleep(auditFlushInterval)
		synctest.Wait()

		variants[0].Message += " (x2)"
		if batch := <-batches; len(batch) != auditQueueCapacity || !slices.Equal(batch[:len(variants)], variants) {
			t.Errorf("drained batch has %d rows, first rows = %#v", len(batch), batch[:min(len(batch), len(variants))])
		}
		if want := (auditDrops{rejected: 1, failed: 1}); reported != want {
			t.Errorf("drops = %+v, want %+v", reported, want)
		}
	})
}

func TestAuditQueueReportsDeadlineAndLateDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, releaseWrite, releaseReport := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
		drops := make(chan auditDrops, 12)
		queue := auditQueue{
			write: func(ctx context.Context, _ []gateway.AuditLog) error {
				started <- struct{}{}
				<-releaseWrite
				return ctx.Err()
			},
			report: func(counts auditDrops) {
				drops <- counts
				<-releaseReport
			},
		}
		queue.enqueue(gateway.AuditLog{Event: "first batch"})
		<-started
		for range 3 {
			queue.enqueue(gateway.AuditLog{Event: "pending batch"})
		}
		closeCtx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		time.AfterFunc(2*time.Millisecond, func() { close(releaseReport) })
		begin := time.Now()
		if err := queue.close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("close = %v, want deadline exceeded while the writer is active", err)
		}
		synctest.Wait()
		if elapsed := time.Since(begin); len(drops) != 1 || <-drops != (auditDrops{abandoned: 4}) || elapsed != time.Millisecond {
			t.Errorf("shutdown at %v, want 1ms with 4 abandoned events reported and the sink still stalled", elapsed)
		}
		close(releaseWrite)
		<-queue.done
		for range 8 {
			queue.enqueue(gateway.AuditLog{Event: "after close"})
		}
		time.Sleep(2 * auditFlushInterval)
		synctest.Wait()
		if len(drops) != 1 || <-drops != (auditDrops{rejected: 8}) {
			t.Error("expected one report for 8 late rejections and no second report for abandonment")
		}
	})
}
