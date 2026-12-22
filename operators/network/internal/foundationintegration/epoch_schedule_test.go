//go:build integration

package foundationintegration

import (
	"context"
	"fmt"
	"testing"

	api "github.com/cylewitruk-stacks/stacks-k8s/apis/network/v1alpha2"
	"github.com/cylewitruk-stacks/stacks-k8s/operators/network/internal/foundation"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// verifyEpochScheduleSchema admits schedules through 4.0 or 4.1 and rejects any other shape.
func verifyEpochScheduleSchema(t *testing.T, ctx context.Context, c client.Client) {
	t.Helper()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "epoch-schedules"}}
	if err := c.Create(ctx, namespace); err != nil {
		t.Fatal(err)
	}
	through41 := foundation.DefaultEpochs()
	early41 := foundation.DefaultEpochs()
	early41[14].StartHeight = early41[13].StartHeight - 1
	renamed := foundation.DefaultEpochs()
	renamed[14].Name = "4.0"
	cases := []struct {
		name   string
		epochs []api.Epoch
		admit  bool
	}{
		{"through-4-0", through41[:14], true},
		{"through-4-1", through41, true},
		{"without-4-0", through41[:13], false},
		{"beyond-4-1", append(foundation.DefaultEpochs(), api.Epoch{Name: "4.1", StartHeight: 400}), false},
		{"4-1-before-4-0", early41, false},
		{"duplicate-4-0", renamed, false},
	}
	for i, tc := range cases {
		schedule := &api.StacksEpochSchedule{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("schedule-%d", i), Namespace: namespace.Name},
			Spec:       api.StacksEpochScheduleSpec{Epochs: tc.epochs},
		}
		err := c.Create(ctx, schedule, client.FieldValidation("Strict"))
		if tc.admit && err != nil {
			t.Fatalf("epoch schedule %s rejected: %v", tc.name, err)
		}
		if !tc.admit && !apierrors.IsInvalid(err) {
			t.Fatalf("epoch schedule %s admitted or failed otherwise: %v", tc.name, err)
		}
	}
}
