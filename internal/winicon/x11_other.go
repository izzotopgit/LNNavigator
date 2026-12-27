//go:build !linux

package winicon

// Apply is a no-op outside Linux/X11.
func Apply() func() { return func() {} }
