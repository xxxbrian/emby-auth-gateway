package pbstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

func TestAuditQueueBatchesAndCoalescesUnderPressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		batches := make(chan []gateway.AuditLog, 2)
		release := make(chan struct{})
		drops := make(chan [2]uint64, 2)
		queue := auditQueue{
			write: func(ctx context.Context, entries []gateway.AuditLog) error {
				batches <- entries
				select {
				case <-release:
					if entries[0].Event == "login_success" {
						return errors.New("fixture write failure")
					}
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			report: func(rejected, failed uint64) { drops <- [2]uint64{rejected, failed} },
		}
		queue.enqueue(gateway.AuditLog{Event: "login_success", GatewayUserID: "fixture"})
		if first := <-batches; len(first) != 1 || first[0].Event != "login_success" {
			t.Errorf("first batch = %#v", first)
		}
		denial := gateway.AuditLog{Event: "path_denied", RemoteIP: "192.0.2.1", Path: "/Fixture", Message: "fixture denied"}
		queue.enqueue(denial)
		otherIP, otherEvent, associated := denial, denial, denial
		otherIP.RemoteIP = "192.0.2.2"
		otherEvent.Event = "path_policy_error"
		associated.GatewayUserID = "fixture"
		queue.enqueue(otherIP)
		queue.enqueue(otherEvent)
		queue.enqueue(associated)
		queue.enqueue(associated)
		for index := range auditQueueCapacity - 5 {
			queue.enqueue(gateway.AuditLog{Event: denial.Event, RemoteIP: denial.RemoteIP, Path: fmt.Sprintf("/Fixture/%d", index)})
		}
		queue.enqueue(denial)
		queue.enqueue(gateway.AuditLog{Event: "overflow"})
		close(release)
		queue.close(t.Context())

		batch := <-batches
		if len(batch) != auditQueueCapacity || batch[0].Message != "fixture denied (x2)" ||
			batch[1] != otherIP || batch[2] != otherEvent || batch[3] != associated || batch[4] != associated {
			t.Errorf("drained batch = %#v", batch)
		}
		if len(drops) != 2 || <-drops != [2]uint64{0, 1} || <-drops != [2]uint64{1, 0} {
			t.Error("expected one failed write followed by one rejected event")
		}
	})
}

func TestAuditQueueShutdownDeadlineCountsFailedEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, 2)
		drops := make(chan [2]uint64, 2)
		queue := auditQueue{
			write: func(ctx context.Context, _ []gateway.AuditLog) error {
				started <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			},
			report: func(rejected, failed uint64) { drops <- [2]uint64{rejected, failed} },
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
		if elapsed := time.Since(begin); elapsed != time.Millisecond {
			t.Errorf("shutdown elapsed = %v, want %v", elapsed, time.Millisecond)
		}
		<-queue.done
		total := [2]uint64{}
		for len(drops) > 0 {
			count := <-drops
			total[0] += count[0]
			total[1] += count[1]
		}
		if total != [2]uint64{0, 4} {
			t.Errorf("drop counts = %v, want [0 4]", total)
		}
	})
}
