//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/google/uuid"
	computepb "go.cbws.cloud/api/compute/v1alpha1"
	computesdk "go.cbws.cloud/sdk/cbws/compute/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

type machines struct {
	t       *testing.T
	project string
	client  *computesdk.Client
	// createMetadata is sent as gRPC metadata with CreateMachine, as
	// key/value pairs.
	createMetadata []string
}

func withIdempotencyKey(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "Idempotency-Key", uuid.NewString())
}

func (m *machines) name(id string) string {
	return "projects/" + m.project + "/machines/" + id
}

// create creates a machine, registers its deletion, and returns it once the
// create operation is done.
func (m *machines) create(ctx context.Context, id string, machine *computepb.Machine) *computepb.Machine {
	m.t.Helper()
	name := m.name(id)
	m.t.Logf("creating machine %s", name)

	callCtx := withIdempotencyKey(ctx)
	if len(m.createMetadata) > 0 {
		callCtx = metadata.AppendToOutgoingContext(callCtx, m.createMetadata...)
	}
	op, err := m.client.UnderlyingClient().CreateMachine(callCtx, &computepb.CreateMachineRequest{
		Parent:    "projects/" + m.project,
		MachineId: id,
		Machine:   machine,
	})
	// Register deletion before checking the error: a failed call may still
	// have created the machine.
	m.t.Cleanup(func() { m.delete(context.Background(), id) })
	if err != nil {
		m.t.Fatalf("creating machine %s: %v", name, err)
	}
	if err := m.wait(ctx, op); err != nil {
		m.t.Fatalf("creating machine %s: %v", name, err)
	}

	// The address can be set some time after the create operation is done.
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	start := time.Now()
	for {
		got, err := m.client.UnderlyingClient().GetMachine(waitCtx, &computepb.GetMachineRequest{Name: name})
		if err != nil {
			m.t.Fatalf("reading machine %s: %v", name, err)
		}
		if got.GetAddress() != "" {
			m.t.Logf("machine %s is %s at %s (address after %s)", name, got.GetState(), got.GetAddress(),
				time.Since(start).Round(time.Second))
			return got
		}
		select {
		case <-waitCtx.Done():
			m.t.Fatalf("machine %s has no IPv4 address after %s (state %s)", name,
				time.Since(start).Round(time.Second), got.GetState())
		case <-time.After(5 * time.Second):
		}
	}
}

// delete deletes a machine and waits for it. A missing machine is not an error.
func (m *machines) delete(ctx context.Context, id string) {
	name := m.name(id)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	op, err := m.client.UnderlyingClient().DeleteMachine(withIdempotencyKey(ctx), &computepb.DeleteMachineRequest{Name: name})
	if status.Code(err) == codes.NotFound {
		return
	}
	if err == nil {
		err = m.wait(ctx, op)
	}
	if err != nil {
		m.t.Errorf("deleting machine %s, delete it by hand: %v", name, err)
		return
	}
	m.t.Logf("deleted machine %s", name)
}

func (m *machines) wait(ctx context.Context, op *longrunningpb.Operation) error {
	ops := m.client.Longrunning()
	for !op.GetDone() {
		next, err := ops.WaitOperation(ctx, &longrunningpb.WaitOperationRequest{
			Name:    op.GetName(),
			Timeout: durationpb.New(25 * time.Second),
		})
		if err != nil {
			code := status.Code(err)
			if (code == codes.DeadlineExceeded || code == codes.Unavailable) && ctx.Err() == nil {
				time.Sleep(time.Second)
				continue
			}
			return fmt.Errorf("waiting for %s: %w", op.GetName(), err)
		}
		op = next
	}
	if e := op.GetError(); e != nil {
		return fmt.Errorf("%s failed: %s (code %d)", op.GetName(), e.GetMessage(), e.GetCode())
	}
	return nil
}
