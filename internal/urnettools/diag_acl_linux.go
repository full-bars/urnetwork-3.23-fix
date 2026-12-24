package urnettools

import (
	"encoding/binary"
	"errors"
	"slices"

	"golang.org/x/sys/unix"
)

// diagFdACL returns the POSIX access ACL of the open file, or nil when its
// mode bits are its whole permissions. An error means the permissions cannot
// be evaluated here.
func diagFdACL(fd int) ([]byte, error) {
	// NFSv4 ACLs have rules of their own, which are not evaluated.
	if _, err := unix.Fgetxattr(fd, "system.nfs4_acl", nil); err == nil {
		return nil, errors.New("the file has an NFSv4 ACL")
	}
	// The kernel limits an extended attribute value to 64 KiB.
	buf := make([]byte, 64<<10)
	n, err := unix.Fgetxattr(fd, "system.posix_acl_access", buf)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// Entry tags of a POSIX ACL.
const (
	diagACLUser  = 0x02
	diagACLOwner = 0x04 // the owning group
	diagACLGroup = 0x08
	diagACLMask  = 0x10
	diagACLOther = 0x20
)

// diagACLGrants applies a POSIX access ACL for an account that does not own
// the file, the way the kernel does: a named-user entry decides alone, then
// any matching group entry, then others. nil groups means they are unknown,
// so every group entry and others must grant the bit. A value that cannot be
// parsed grants nothing.
func diagACLGrants(acl []byte, fileGID, uid uint32, groups []uint32, bit uint32) bool {
	if len(acl) < 4 || (len(acl)-4)%8 != 0 || binary.LittleEndian.Uint32(acl) != 2 {
		return false
	}
	mask, other := uint32(7), uint32(0)
	named, userPerm := false, uint32(0)
	matched, matchedGrants, everyGroupGrants := false, false, true
	type groupEntry struct{ gid, perm uint32 }
	var entries []groupEntry
	for e := acl[4:]; len(e) > 0; e = e[8:] {
		tag := binary.LittleEndian.Uint16(e)
		perm := uint32(binary.LittleEndian.Uint16(e[2:]))
		id := binary.LittleEndian.Uint32(e[4:])
		switch tag {
		case diagACLUser:
			if id == uid {
				named, userPerm = true, perm
			}
		case diagACLOwner:
			entries = append(entries, groupEntry{fileGID, perm})
		case diagACLGroup:
			entries = append(entries, groupEntry{id, perm})
		case diagACLMask:
			mask = perm
		case diagACLOther:
			other = perm
		}
	}
	if named {
		return userPerm&mask&bit != 0
	}
	for _, e := range entries {
		grants := e.perm&mask&bit != 0
		everyGroupGrants = everyGroupGrants && grants
		if slices.Contains(groups, e.gid) {
			matched = true
			matchedGrants = matchedGrants || grants
		}
	}
	switch {
	case groups == nil:
		return everyGroupGrants && other&bit != 0
	case matched:
		return matchedGrants
	}
	return other&bit != 0
}
