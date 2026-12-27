package waits

// What a desk's close says its wait was about (qits-5450).

import (
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

func TestADesksCloseSaysItsSubject(t *testing.T) {
	const rr, step = "releaseRequestQualifiedId", ReleaseRequestStepChanged
	request := apigen.WaitSubjectKindReleaseRequest.String()
	other := apigen.WaitSubjectKindOther.String()
	for name, c := range map[string]struct {
		selection *selection.Selection
		kind, ref string
	}{
		"a release request": {sel(t, ReleaseRequestStateChanged, group(exact(rr, "qits-qits-rr-1"))), request, "qits-qits-rr-1"},
		"a work item": {sel(t, EntityTransitioned, group(exact("entities[].entityId", "e-1"))),
			apigen.WaitSubjectKindWorkItem.String(), "e-1"},
		"a step of a request": {sel(t, step, group(exact(rr, "qits-qits-rr-2"), exact("state", "FAILED"))),
			request, "qits-qits-rr-2"},
		"steps of one request": {sel(t, step, group(exact(rr, "qits-qits-rr-3"), exact("state", "FAILED")),
			group(exact(rr, "qits-qits-rr-3"), exact("state", "SUCCEEDED"))), request, "qits-qits-rr-3"},
		"steps of two requests":   {sel(t, step, group(exact(rr, "qits-qits-rr-4")), group(exact(rr, "qits-qits-rr-5"))), other, ""},
		"a group with no request": {sel(t, step, group(exact(rr, "qits-qits-rr-6")), group(exact("state", "FAILED"))), other, ""},
		"a request by prefix": {sel(t, step, group(exact(rr, "qits-qits-rr-7"),
			selection.Condition{Path: rr, Op: selection.Prefix, Value: "qits-"})), other, ""},
		"a timer": {nil, apigen.WaitSubjectKindTimer.String(), ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			d := decl("look", c.selection, nil)
			if c.selection == nil {
				d = decl("look", nil, minutes(60))
			}
			w := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), d, ""))(t)
			e.expire(w.ID, DefaultTimeout)
			e.s.Sweep(e.ctx())
			e.exec("update agent_wait set announced_at = null where id = $1", w.ID)
			e.s.Sweep(e.ctx())

			evs := e.bus.of(NameDeskWaitClosed, w.ID)
			eq(t, len(evs), 2)
			p := payloadOf[deskWaitClosed](t, evs[0].Payload)
			eq(t, deref(p.SubjectKind), c.kind)
			eq(t, deref(p.SubjectRef), c.ref)
			// The qualified id is the row's, which the lookup fills; a step's request is in the selection.
			qid := c.ref
			if c.selection == nil || c.selection.Event != step {
				qid = deref(e.wait(w.ID).SubjectQualifiedID)
			}
			eq(t, deref(p.SubjectQualifiedID), qid)
			eq(t, jsonOf(t, evs[1].Payload), jsonOf(t, evs[0].Payload), "the same facts")
			if c.ref == "" && (p.SubjectRef != nil || p.SubjectQualifiedID != nil) {
				t.Fatal("no ref is left out")
			}
			// The row keeps what ParseSubject read.
			if c.selection != nil && c.selection.Event == step {
				eq(t, deref(e.wait(w.ID).SubjectKind), other)
			}
		})
	}
}
