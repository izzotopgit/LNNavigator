// Package assets embeds application icon PNGs shared by the binary and desktop files.
package assets

import _ "embed"

//go:embed icons/lnn-32.png
var Icon32PNG []byte

//go:embed icons/lnn-48.png
var Icon48PNG []byte
