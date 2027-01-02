package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
)

// The first step's input is the run input with its params over it (ADR-0094): a field that they set is not asked of the
// run input, nor is a run refused without it, while the step's other fields and a later step's params change nothing.
func TestIssue1678_ParamsOfTheFirstStepAreNotAskedOfTheRun(t *testing.T) {
	first, second := fnStep("first", "oci:a"), fnStep("second", "oci:b", "first")
	first.Params, second.Params = json.RawMessage(`{"process":"measure"}`), json.RawMessage(`{"day":"mon"}`)
	c := fakeContracts{byImage: map[string]v1.WorkflowContract{
		"oci:a": {Input: obj(map[string]string{"process": "string", "day": "string"}, "process", "day"), Output: obj(map[string]string{"n": "integer"}, "n")},
		"oci:b": {Input: obj(map[string]string{"n": "integer", "day": "string"}, "n", "day")},
	}}
	wf, _ := reconcileWF(t, newStore(t), c, first, second)
	require.True(t, ready(wf), "%+v", wf.Status.Conditions)
	require.Equal(t, []string{"day"}, v1.ParseSchemaView(wf.Status.Contract.Input).Required)
	require.Empty(t, v1.CheckInput(sc(`{"day":"mon"}`), wf.Status.Contract.Input))

	f := newFake()
	rec, err := newTestEngine(t, f, Config{}).Execute(context.Background(), "default", "run", "wf", wf.Spec, sc(`{"day":"mon"}`),
		StartOptions{Contract: wf.Status.Contract})
	require.NoError(t, err)
	require.Equal(t, runSucceeded, rec.Phase)
	require.JSONEq(t, `{"day":"mon","process":"measure"}`, string(f.inputs["first"]))
}

// Two first steps: one's params do not stand in for a field the other still takes from the run input.
func TestIssue1678_EachFirstStepAnswersForItself(t *testing.T) {
	x, y := step("x", ""), step("y", "")
	x.Params = json.RawMessage(`{"id":"a"}`)
	rs := newRunState(spec(x, y))
	rs.steps["y"].dependsOn = nil // make y a second root
	needsID := v1.WorkflowContract{Input: obj(map[string]string{"id": "string"}, "id")}
	c, err := deriveWorkflowContract(rs, map[v1.ObjectName]v1.WorkflowContract{"x": needsID, "y": needsID})
	require.NoError(t, err)
	require.Equal(t, []string{"id"}, v1.ParseSchemaView(c.Input).Required)
}

// A run may leave out a field that the first step's params set, so a later condition that reads it says what to do then.
func TestIssue1678_AConditionOnSuchAFieldNeedsAGuard(t *testing.T) {
	for condition, isReady := range map[string]bool{
		`${{ input.process === "measure" }}`:                                false,
		`${{ input.process !== undefined && input.process === "measure" }}`: true,
	} {
		first, second := fnStep("first", "oci:a"), fnStep("second", "oci:b", "first")
		first.Params, second.When = json.RawMessage(`{"process":"measure"}`), &v1.StepWhen{Condition: condition}
		c := fakeContracts{byImage: map[string]v1.WorkflowContract{
			"oci:a": {Input: obj(map[string]string{"process": "string"}, "process")},
			"oci:b": {},
		}}
		wf, _ := reconcileWF(t, newStore(t), c, first, second)
		require.Equal(t, isReady, ready(wf), "%s: %+v", condition, wf.Status.Conditions)
		if !isReady {
			require.Contains(t, fmt.Sprint(wf.Status.Conditions), `optional field "input.process" must declare a default or be guarded`)
		}
	}
}
