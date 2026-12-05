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
		batches := make(chan []gateway.AuditLog, 2)
		release := make(chan struct{})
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
			report: func(drops auditDrops) {
				reported.rejected += drops.rejected
				reported.failed += drops.failed
				reported.abandoned += drops.abandoned
			},
		}
		queue.enqueue(gateway.AuditLog{Event: "login_success", GatewayUserID: "fixture"})
		<-batches
		denial := gateway.AuditLog{Event: "login_failure", RemoteIP: "192.0.2.1", Path: "/Fixture", Message: "fixture denied", Status: 401}
		queue.enqueue(denial)
		variants := []gateway.AuditLog{denial, denial, denial, denial, denial, denial, denial}
		variants[0].RemoteIP = "192.0.2.2"
		variants[1].Event = "path_policy_error"
		variants[2].Status = 500
		variants[3].ErrorKind = "store_unavailable"
		variants[4].Message = "fixture blocked"
		variants[5].GatewayUserID, variants[6].GatewayUserID = "fixture", "fixture"
		for _, entry := range variants {
			queue.enqueue(entry)
		}
		for index := range auditQueueCapacity - len(variants) - 1 {
			queue.enqueue(gateway.AuditLog{Event: denial.Event, RemoteIP: denial.RemoteIP, Path: fmt.Sprintf("/Fixture/%d", index)})
		}
		queue.enqueue(denial)
		queue.enqueue(gateway.AuditLog{Event: "overflow"})
		close(release)
		queue.close(t.Context())

		denial.Message += " (x2)"
		want := append([]gateway.AuditLog{denial}, variants...)
		if batch := <-batches; len(batch) != auditQueueCapacity || !slices.Equal(batch[:len(want)], want) {
			t.Errorf("drained batch has %d rows, first rows = %#v", len(batch), batch[:min(len(batch), len(want))])
		}
		if want := (auditDrops{rejected: 1, failed: 1}); reported != want {
			t.Errorf("drops = %+v, want %+v", reported, want)
		}
	})
}

func TestAuditQueueReportsDeadlineAndLateDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}, 2), make(chan struct{})
		drops := make(chan auditDrops, 12)
		queue := auditQueue{
			write: func(ctx context.Context, _ []gateway.AuditLog) error {
				started <- struct{}{}
				<-release
				return ctx.Err()
			},
			report: func(counts auditDrops) { drops <- counts },
		}
		queue.enqueue(gateway.AuditLog{Event: "first batch"})
		<-started
		for range 3 {
			queue.enqueue(gateway.AuditLog{Event: "pending batch"})
		}
		closeCtx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		begin := time.Now()
		queue.close(closeCtx)
		if elapsed := time.Since(begin); elapsed != time.Millisecond || len(drops) != 1 || <-drops != (auditDrops{abandoned: 4}) {
			t.Errorf("shutdown at %v must report 4 abandoned events before returning", elapsed)
		}
		close(release)
		<-queue.done
		for range 8 {
			queue.enqueue(gateway.AuditLog{Event: "after close"})
		}
		time.Sleep(auditFlushInterval)
		synctest.Wait()
		if len(drops) != 1 || <-drops != (auditDrops{rejected: 8}) {
			t.Error("expected one report for 8 late rejections and no second report for abandonment")
		}
	})
}
