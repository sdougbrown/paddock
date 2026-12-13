// Package images embeds the Dockerfile of the base image every paddock layer chain starts from.
package images

import (
	_ "embed"
	"fmt"
	"regexp"
)

// BaseDockerfile is the base image's Dockerfile.
//
//go:embed paddock-base/Dockerfile
var BaseDockerfile []byte

// ClaudeDockerfile installs the optional Claude Code compatibility layer.
//
//go:embed claude/Dockerfile
var ClaudeDockerfile []byte

var ClaudeCodeVersion = mustClaudeCodeVersion(ClaudeDockerfile)

var claudeCodeInstall = regexp.MustCompile(`@anthropic-ai/claude-code@(\S+)`)

func claudeCodeVersion(dockerfile []byte) (string, error) {
	m := claudeCodeInstall.FindAllSubmatch(dockerfile, -1)
	if len(m) != 1 {
		return "", fmt.Errorf("want one pinned @anthropic-ai/claude-code install, found %d", len(m))
	}
	return string(m[0][1]), nil
}

func mustClaudeCodeVersion(dockerfile []byte) string {
	v, err := claudeCodeVersion(dockerfile)
	if err != nil {
		panic("images: Claude Dockerfile: " + err.Error())
	}
	return v
}
