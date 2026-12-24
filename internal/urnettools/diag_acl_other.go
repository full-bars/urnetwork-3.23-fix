//go:build unix && !linux && !darwin

package urnettools

// diagFdACL returns nil: the ACLs of the BSDs cannot be read from
// pure Go, so only the mode bits decide there.
func diagFdACL(int) ([]byte, error) { return nil, nil }

// diagACLGrants is not reached without an ACL.
func diagACLGrants([]byte, uint32, uint32, []uint32, uint32) bool { return false }
