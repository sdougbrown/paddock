package config

import (
	"errors"
	"strings"
)

const ProjectFile = "paddock.toml"

// Provisioning lists requested features that need more than checkout mounts.
func (p *Project) Provisioning() []string {
	var features []string
	if p.Tools != nil {
		features = append(features, "tools")
	}
	if p.Setup != nil {
		features = append(features, "setup")
	}
	if p.Botfiles != nil {
		features = append(features, "botfiles")
	}
	return features
}

// Project declares requirements, never operator access.
type Project struct {
	Version  int              `toml:"version"`
	Protect  []string         `toml:"protect"`
	Tools    *ProjectTools    `toml:"tools"`
	Setup    *ProjectSetup    `toml:"setup"`
	Botfiles *ProjectBotfiles `toml:"botfiles"`
}

type ProjectTools struct {
	Manifest *string `toml:"manifest"`
}
type ProjectSetup struct {
	Command []string `toml:"command"`
	Inputs  []string `toml:"inputs"`
}
type ProjectBotfiles struct {
	Bundle string `toml:"bundle"`
}

func DecodeProject(data []byte) (*Project, error) {
	var p Project
	if err := decodeProject(ProjectFile, data, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (p *Project) validate() error {
	if p.Version != 1 {
		return errors.New("version: expected 1")
	}
	if p.Tools != nil && p.Tools.Manifest != nil && *p.Tools.Manifest != "mise.toml" && *p.Tools.Manifest != ".mise.toml" {
		return errors.New("tools.manifest: expected mise.toml or .mise.toml")
	}
	if p.Setup != nil {
		if len(p.Setup.Command) == 0 || p.Setup.Command[0] == "" {
			return errors.New("setup.command: nonempty argv is required")
		}
		for _, arg := range p.Setup.Command {
			if strings.ContainsRune(arg, 0) {
				return errors.New("setup.command: NUL is not allowed")
			}
		}
		if p.Setup.Inputs == nil {
			return errors.New("setup.inputs: required (use [] for no checkout inputs)")
		}
	}
	if p.Botfiles != nil && !nameRe.MatchString(p.Botfiles.Bundle) {
		return errors.New("botfiles.bundle: expected an operator binding name")
	}
	return nil
}
