// Package botfiles exposes the Paddock-owned portable home installer.
package botfiles

import _ "embed"

// The standalone starter must work after copying examples/botfiles alone.
//go:generate cp install.py ../../examples/botfiles/install.py

//go:embed install.py
var installer string

const Digest = "sha256:7944116ed7a5b36ad6511c1e3f2872cb1e8dae844208214a2a49c8f77e42a579"

func Installer() []byte { return []byte(installer) }
