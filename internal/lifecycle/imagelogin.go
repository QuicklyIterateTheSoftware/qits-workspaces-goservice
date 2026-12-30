package lifecycle

import (
	"context"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The registry login of a container request (qits-5487): a node that does not have the image pulls it with
// that. It is a new token, of a kind that qits-idp gives no role: the registry lets
// every valid token pull and none without qits:ci-run push. nodes-control seals it for the node, and nothing
// here keeps, logs or shows it. The preparation and the filling of one start share one: nodes-control joins the
// pulls of an image only when their logins are equal.

const (
	// imagePullKind is the context kind of such a token at qits-idp.
	imagePullKind = "image-pull"
	// imagePullLife is how long one lasts: longer than a start waits for its container. After it nodes-control
	// still has the dead one, for a container that it starts again.
	imagePullLife = 30 * time.Minute
	// imageLoginWithin is how long a start waits for one. It goes on without, as the node may have the image.
	imageLoginWithin = 5 * time.Second
	// imagePullUser goes with a token as the password. The registry takes any name.
	imagePullUser = "token"
	// notPulled is how nodes-control says that a node could not get an image; its contract has no code for it.
	notPulled = "could not be pulled"
)

// imageLogin is a new login for the containers of image that reference names, nil when there is none. forget
// deletes it, once nothing pulls with it any more.
func (s *Service) imageLogin(ctx context.Context, reference, node, image string) (login *nodescontrol.RegistryLogin, forget func()) {
	if !strings.HasPrefix(image, workspaceImage(s.Settings.Domain, "")) {
		return nil, func() {} // no other registry gets a token of this platform
	}
	short, cancel := context.WithTimeout(ctx, imageLoginWithin)
	defer cancel()
	tok, err := s.Tokens.CommissionImagePull(short, reference)
	if err != nil {
		s.log().Warn("no registry login could be had; the container is requested without, and starts only where the image is already",
			"reference", reference, "node", node, "image", image, "error", err)
		return nil, func() {}
	}
	return &nodescontrol.RegistryLogin{Username: imagePullUser, Password: tok.Value}, func() {
		bg, done := context.WithTimeout(context.WithoutCancel(ctx), endStartTimeout)
		defer done()
		s.Tokens.Delete(bg, tok.ID)
	}
}

// ImageNotPulled tells whether the row is FAILED because its node could not get the image, for the container itself or for one that
// prepares its start. Nobody has to mend the workspace then: it starts once the registry answers (qits-5925).
func ImageNotPulled(w store.Workspace) bool {
	return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() && strings.Contains(deref(w.RuntimeError), notPulled)
}

// pulledTooLate tells whether the container failed because its image could not be pulled with a login that had
// ended: nodes-control started it again by its old request, or its node was away. A new request brings a new one.
func (s *Service) pulledTooLate(c nodescontrol.Container) bool {
	return strings.Contains(deref(c.Problem), notPulled) && !c.RequestedAt.IsZero() && s.now().Sub(c.RequestedAt) >= imagePullLife
}
