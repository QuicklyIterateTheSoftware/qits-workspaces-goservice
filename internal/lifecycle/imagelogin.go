package lifecycle

import (
	"context"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

// The registry login of a container request (qits-5487): a node that does not have the image pulls it with
// that. It is a token of its own for each request, of a kind that qits-idp gives no role: the registry lets
// every valid token pull and none without qits:ci-run push. nodes-control seals it for the node, and nothing
// here keeps, logs or shows it.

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

// withImageLogin puts a new login on the request. forget deletes it, once nothing pulls with it any more.
func (s *Service) withImageLogin(ctx context.Context, req *nodescontrol.Request) (forget func()) {
	if !strings.HasPrefix(req.Image, workspaceImage(s.Settings.Domain, "")) {
		return func() {} // no other registry gets a token of this platform
	}
	short, cancel := context.WithTimeout(ctx, imageLoginWithin)
	defer cancel()
	tok, err := s.Tokens.CommissionImagePull(short, req.Reference)
	if err != nil {
		s.log().Warn("no registry login could be had; the container is requested without, and starts only where the image is already",
			"reference", req.Reference, "node", req.Node, "image", req.Image, "error", err)
		return func() {}
	}
	req.RegistryLogin = &nodescontrol.RegistryLogin{Username: imagePullUser, Password: tok.Value}
	return func() {
		bg, done := context.WithTimeout(context.WithoutCancel(ctx), endStartTimeout)
		defer done()
		s.Tokens.Delete(bg, tok.ID)
	}
}

// pulledTooLate tells whether the container failed because its image could not be pulled with a login that had
// ended: nodes-control started it again by its old request, or its node was away. A new request brings a new one.
func (s *Service) pulledTooLate(c nodescontrol.Container) bool {
	return strings.Contains(deref(c.Problem), notPulled) && !c.RequestedAt.IsZero() && s.now().Sub(c.RequestedAt) >= imagePullLife
}
