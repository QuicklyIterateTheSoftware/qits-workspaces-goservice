// Package docker carries the service's build file into the binary for the
// one pin it declares for the code: the qits/workspace image every workspace
// container is started from (qits-3931).
//
// The pin is the Dockerfile's WORKSPACE_IMAGE build argument, because an ARG
// image default in docker/ is a line qits-maintenance's bump train already
// moves when the image releases (as it moves qits-projects-goservice's
// PROJECT_AGENT_IMAGE, qits-3926). Reading it from the embedded file keeps one
// source: the line the train edits is the version this binary launches.
package docker

import (
	_ "embed"
	"fmt"
	"strings"
)

//go:embed Dockerfile
var dockerfile string

// WorkspaceArg is the build argument that holds the pin.
const WorkspaceArg = "WORKSPACE_IMAGE"

// WorkspaceImage is the pinned image's name without its registry host.
const WorkspaceImage = "qits/workspace"

// WorkspaceVersion is the qits/workspace version this build pins.
func WorkspaceVersion() (string, error) {
	return workspaceVersion(dockerfile)
}

// workspaceVersion reads the pin out of a Dockerfile: the default of
// ARG WORKSPACE_IMAGE, which must name qits/workspace at a tag.
func workspaceVersion(file string) (string, error) {
	found := ""
	for _, line := range strings.Split(file, "\n") {
		words := strings.Fields(line)
		if len(words) < 2 || !strings.EqualFold(words[0], "ARG") {
			continue
		}
		for _, w := range words[1:] {
			if value, ok := strings.CutPrefix(w, WorkspaceArg+"="); ok {
				if found != "" {
					return "", fmt.Errorf("the Dockerfile declares %s twice", WorkspaceArg)
				}
				found = value
			}
		}
	}
	if found == "" {
		return "", fmt.Errorf("the Dockerfile declares no %s default", WorkspaceArg)
	}
	slash, colon := strings.LastIndex(found, "/"), strings.LastIndex(found, ":")
	if colon <= slash {
		return "", fmt.Errorf("%s=%s names no tag", WorkspaceArg, found)
	}
	image, tag := unqualified(found[:colon]), found[colon+1:]
	if image != WorkspaceImage {
		return "", fmt.Errorf("%s=%s names %s, not %s", WorkspaceArg, found, image, WorkspaceImage)
	}
	if tag == "" || strings.ContainsAny(tag, "$@") {
		return "", fmt.Errorf("%s=%s names no fixed version", WorkspaceArg, found)
	}
	return tag, nil
}

// unqualified drops a registry host: a first segment carrying '.' or ':',
// or spelled localhost, as docker (and qits-maintenance) decide it.
func unqualified(image string) string {
	first, rest, ok := strings.Cut(image, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return rest
	}
	return image
}
