package signin

import (
	"context"
	"errors"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

// API adapts Service to apigen.SignInControllerEndpoints.
type API struct {
	Service *Service
}

func (a API) ListLogins(ctx context.Context, _ apigen.ListLoginsCall) (apigen.ListLoginsAnswer, error) {
	return apigen.ListLogins200(a.Service.ListLogins(ctx)), nil
}

func (a API) StartSignIn(ctx context.Context, call apigen.StartSignInCall) (apigen.StartSignInAnswer, error) {
	req, err := call.Body(64 << 10)
	if err != nil {
		return apigen.StartSignIn400(apigen.APIError{Message: ErrInvalidHarness.Error()}), nil
	}
	st, err := a.Service.Start(ctx, req.Harness.String())
	switch {
	case errors.Is(err, ErrInvalidHarness):
		return apigen.StartSignIn400(apigen.APIError{Message: err.Error()}), nil
	case errors.Is(err, ErrSignInRunning):
		return apigen.StartSignIn409(apigen.APIError{Code: "SIGN_IN_RUNNING", Message: err.Error()}), nil
	case errors.Is(err, ErrNoNode):
		return apigen.StartSignIn503(apigen.APIError{Message: err.Error()}), nil
	case err != nil:
		return apigen.StartSignInAnswer{}, err
	}
	return apigen.StartSignIn202(st), nil
}

func (a API) GetSignIn(_ context.Context, call apigen.GetSignInCall) (apigen.GetSignInAnswer, error) {
	id := call.SignInID()
	st, err := a.Service.Get(id)
	if errors.Is(err, ErrNotFound) {
		return apigen.GetSignIn404(apigen.APIError{Message: err.Error()}), nil
	}
	if err != nil {
		return apigen.GetSignInAnswer{}, err
	}
	return apigen.GetSignIn200(st), nil
}

func (a API) SubmitSignInCode(ctx context.Context, call apigen.SubmitSignInCodeCall) (apigen.SubmitSignInCodeAnswer, error) {
	id := call.SignInID()
	req, err := call.Body(64 << 10)
	if err != nil {
		return apigen.SubmitSignInCode400(apigen.APIError{Message: ErrInvalidCode.Error()}), nil
	}
	st, err := a.Service.SubmitCode(ctx, id, req.Code)
	switch {
	case errors.Is(err, ErrInvalidCode):
		return apigen.SubmitSignInCode400(apigen.APIError{Message: err.Error()}), nil
	case errors.Is(err, ErrNotFound):
		return apigen.SubmitSignInCode404(apigen.APIError{Message: err.Error()}), nil
	case errors.Is(err, ErrNotAwaiting):
		return apigen.SubmitSignInCode409(apigen.APIError{Message: err.Error()}), nil
	case err != nil:
		return apigen.SubmitSignInCodeAnswer{}, err
	}
	return apigen.SubmitSignInCode202(st), nil
}

func (a API) CancelSignIn(ctx context.Context, call apigen.CancelSignInCall) (apigen.CancelSignInAnswer, error) {
	id := call.SignInID()
	st, err := a.Service.Cancel(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return apigen.CancelSignIn404(apigen.APIError{Message: err.Error()}), nil
	}
	if err != nil {
		return apigen.CancelSignInAnswer{}, err
	}
	return apigen.CancelSignIn202(st), nil
}
