package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// CredentialVolumes tells each qits-system target's credential volume, the Docker volume its runner
// mounts at /claude-home, by the target's id (qits-5341). An operator may have named it
// (QITS_SYSTEM_RUNNER_CREDENTIAL_VOLUME), so it is read, not derived. *TargetVolumeClient is one.
type CredentialVolumes interface {
	CredentialVolumes(ctx context.Context) (map[string]string, error)
}

// TargetVolumeClient reads the credential volumes from qits-system's target list (GET
// /system/api/targets). The leases client reads that list too, but its targets carry no
// credentialVolume.
type TargetVolumeClient struct {
	// URL is qits-system's origin.
	URL string
	// HTTP sends the request with the service's bearer.
	HTTP *http.Client
}

// CredentialVolumes are the targets' credential volumes by their ids; a target that names none is
// left out.
func (c *TargetVolumeClient) CredentialVolumes(ctx context.Context) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.URL, "/")+"/system/api/targets", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	h := c.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	res, err := h.Do(req)
	if err != nil {
		return nil, fmt.Errorf("qits-system could not be asked for its targets: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qits-system answered %d when asked for its targets", res.StatusCode)
	}
	var list []struct {
		ID               string `json:"id"`
		CredentialVolume string `json:"credentialVolume"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxAnswer)).Decode(&list); err != nil {
		return nil, fmt.Errorf("qits-system's targets are unreadable: %w", err)
	}
	if list == nil {
		return nil, errors.New("qits-system answered no list of targets")
	}
	out := map[string]string{}
	for _, t := range list {
		if id := parseUUID(t.ID); id != nil && strings.TrimSpace(t.CredentialVolume) != "" {
			out[id.String()] = strings.TrimSpace(t.CredentialVolume)
		}
	}
	return out, nil
}
