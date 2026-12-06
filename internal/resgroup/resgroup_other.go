//go:build !linux

package resgroup

// Wrap keeps the command exactly as it is: the resource group is a Linux
// feature (ADR 0013, decision 8); macOS and Windows change nothing, silently.
func Wrap(unit, name string, args, env []string) (string, []string, []string, *Launch) {
	return name, args, nil, &Launch{}
}

// WrapTailed is Wrap's tailed form; on this platform there is no scope and
// no tail to run, so it too keeps the command exactly as it is.
func WrapTailed(unit, name string, args, env []string) (string, []string, []string, *Launch) {
	return name, args, nil, &Launch{}
}

// SetRunner exists so every caller compiles the same way; on this platform
// there is nothing to swap.
func SetRunner(r Runner) (restore func()) { return func() {} }

// Unit: no command runs in a scope here.
func (l *Launch) Unit() string { return "" }

// End has nothing to stop here.
func (l *Launch) End() {}
