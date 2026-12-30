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

// TargetReserve is what a qits-system target keeps of its node's memory for qits-system (qits-5341):
// its release budget, which granted release leases may fill up to its total, and the node's own
// reserve. A node a workspace container is placed on that is also a target keeps both free.
type TargetReserve struct {
	ID, Name string
	// ReleaseMb is releaseMemory.total, 0 when the target has no release budget.
	ReleaseMb int64
	// NodeReserveBytes is memory.nodeMemoryReserveBytes, 0 when not told.
	NodeReserveBytes int64
	// MemoryMaxBytes is memory.memoryMaxBytes, what the node's containers may use together; 0 when not told.
	MemoryMaxBytes int64
	// GitMirror: its node keeps a git mirror, which a workspace can be filled from (qits-5400).
	GitMirror bool
}

// TargetReserves tells each qits-system target's reserve. *TargetVolumeClient is one.
type TargetReserves interface {
	TargetReserves(ctx context.Context) ([]TargetReserve, error)
}

// TargetNames tells each qits-system target's name by its id. *TargetVolumeClient is one.
type TargetNames interface {
	TargetNames(ctx context.Context) (map[string]string, error)
}

// target is a target of qits-system's list, the fields this service reads.
type target struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	CredentialVolume string `json:"credentialVolume"`
	GitMirror        bool   `json:"gitMirror"`
	ReleaseMemory    *struct {
		Total int64 `json:"total"`
	} `json:"releaseMemory"`
	Memory *struct {
		NodeMemoryReserveBytes int64 `json:"nodeMemoryReserveBytes"`
		MemoryMaxBytes         int64 `json:"memoryMaxBytes"`
	} `json:"memory"`
}

// targets reads qits-system's target list (GET /system/api/targets).
func (c *TargetVolumeClient) targets(ctx context.Context) ([]target, error) {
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
	var list []target
	if err := json.NewDecoder(io.LimitReader(res.Body, maxAnswer)).Decode(&list); err != nil {
		return nil, fmt.Errorf("qits-system's targets are unreadable: %w", err)
	}
	if list == nil {
		return nil, errors.New("qits-system answered no list of targets")
	}
	return list, nil
}

// CredentialVolumes are the targets' credential volumes by their ids; a target that names none is
// left out.
func (c *TargetVolumeClient) CredentialVolumes(ctx context.Context) (map[string]string, error) {
	list, err := c.targets(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, t := range list {
		if id := parseUUID(t.ID); id != nil && strings.TrimSpace(t.CredentialVolume) != "" {
			out[id.String()] = strings.TrimSpace(t.CredentialVolume)
		}
	}
	return out, nil
}

// TargetNames are the targets' names by their ids.
func (c *TargetVolumeClient) TargetNames(ctx context.Context) (map[string]string, error) {
	list, err := c.targets(ctx)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(list))
	for _, t := range list {
		key := t.ID
		if id := parseUUID(t.ID); id != nil {
			key = id.String()
		}
		names[key] = t.Name
	}
	return names, nil
}

// TargetReserves are the targets' release budgets and node reserves, by their names and ids.
func (c *TargetVolumeClient) TargetReserves(ctx context.Context) ([]TargetReserve, error) {
	list, err := c.targets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]TargetReserve, 0, len(list))
	for _, t := range list {
		r := TargetReserve{ID: t.ID, Name: t.Name, GitMirror: t.GitMirror}
		if id := parseUUID(t.ID); id != nil {
			r.ID = id.String()
		}
		if t.ReleaseMemory != nil {
			r.ReleaseMb = max(t.ReleaseMemory.Total, 0)
		}
		if t.Memory != nil {
			r.NodeReserveBytes = max(t.Memory.NodeMemoryReserveBytes, 0)
			r.MemoryMaxBytes = max(t.Memory.MemoryMaxBytes, 0)
		}
		out = append(out, r)
	}
	return out, nil
}
