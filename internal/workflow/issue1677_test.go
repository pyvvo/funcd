package workflow

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
)

// A condition reads a step whose name has a hyphen: the Workflow is Ready, and a run takes the branch (ADR-0095, amended).
func TestIssue1677_AConditionReadsAStepWithAHyphen(t *testing.T) {
	for name, tc := range map[string]struct {
		condition string
		want      v1.StepPhase
	}{
		"true":  {condition: `${{ step["img-to-3d"].output.n > 0 }}`, want: v1.StepSucceeded},
		"false": {condition: `${{ step["img-to-3d"].output.n > 9 }}`, want: v1.StepSkipped},
	} {
		t.Run(name, func(t *testing.T) {
			place := fnStep("place", "oci:b", "img-to-3d")
			place.When = &v1.StepWhen{Condition: tc.condition}
			c := fakeContracts{byImage: map[string]v1.WorkflowContract{
				"oci:a": {Output: obj(map[string]string{"n": "integer"}, "n")},
				"oci:b": {Input: obj(map[string]string{"n": "integer"}, "n")},
			}}
			wf, _ := reconcileWF(t, newStore(t), c, fnStep("img-to-3d", "oci:a"), place)
			require.True(t, ready(wf), "%+v", wf.Status.Conditions)

			f := newFake()
			f.outputs["img-to-3d"] = sc(`{"n":3}`)
			rec, err := newTestEngine(t, f, Config{}).Execute(context.Background(), "default", "run", "wf", wf.Spec, nil, StartOptions{})
			require.NoError(t, err)
			require.Equal(t, tc.want, phaseOf(rec, "place"))
		})
	}
}
