package agents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// The issues that this service files for a person (qits-5823), in the way of qits-deployments.

// OpenIssue files an issue in the project with the slug, and answers its qualified id.
func (c *ProjectsClient) OpenIssue(ctx context.Context, projectSlug, title, description string) (string, error) {
	var filed struct {
		QualifiedID string `json:"qualifiedId"`
	}
	if err := c.do(ctx, http.MethodPost, "/projects/api/work", map[string]string{"archetype": "ISSUE", "project": projectSlug, "title": title,
		"description": description}, &filed); err != nil {
		return "", err
	}
	if strings.TrimSpace(filed.QualifiedID) == "" {
		return "", errors.New("qits-projects filed the issue without naming it")
	}
	return filed.QualifiedID, nil
}

// FindOpenIssue is the qualified id of the open issue with that title, "" when there is none.
func (c *ProjectsClient) FindOpenIssue(ctx context.Context, title string) (string, error) {
	var list struct {
		Entities []struct {
			Title       string `json:"title"`
			QualifiedID string `json:"qualifiedId"`
		} `json:"entities"`
	}
	if err := c.do(ctx, http.MethodGet, "/projects/api/work?archetype=ISSUE&status=OPEN", nil, &list); err != nil {
		return "", err
	}
	for _, i := range list.Entities {
		if i.Title == title {
			return i.QualifiedID, nil
		}
	}
	return "", nil
}

// ResolveIssue resolves the issue; one that is gone (404) or closed already (409) is no error.
func (c *ProjectsClient) ResolveIssue(ctx context.Context, qualifiedID, reason string) error {
	err := c.do(ctx, http.MethodPost, "/projects/api/work/"+url.PathEscape(qualifiedID)+"/status", map[string]string{"target": "RESOLVED", "reason": reason}, nil)
	switch statusOf(err) {
	case http.StatusNotFound, http.StatusConflict:
		return nil
	}
	if err != nil {
		return fmt.Errorf("the issue %s could not be resolved: %w", qualifiedID, err)
	}
	return nil
}
