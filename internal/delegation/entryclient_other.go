//go:build !unix

package delegation

// ExecMainSession is never called where the bridge listens nowhere.
func ExecMainSession(program string, args, env []string) error {
	return ErrUnsupportedSystem
}
