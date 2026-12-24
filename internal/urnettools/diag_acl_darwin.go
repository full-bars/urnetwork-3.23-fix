package urnettools

import (
	"encoding/binary"
	"errors"
	"unsafe"

	"golang.org/x/sys/unix"
)

// macOS keeps an ACL beside the mode bits, and a deny entry wins over them.
// Its entries name accounts by UUID, which cannot be resolved without the
// system libraries, so any entry that denies the read or search is taken to
// apply. Allow entries only widen access and are left out: the mode bits then
// decide, which can only refuse more.

const (
	diagAttrExtendedSecurity = 0x00400000
	diagFilesecMagic         = 0x012cc16d
	diagFilesecNoACL         = 0xffffffff
	diagACEKindMask          = 0xf
	diagACEDeny              = 2
	// Read of a file or listing of a directory, and execute or search.
	diagACEReadBits = 1<<1 | 1<<3 |
		// generic all, execute and read, which the kernel expands to the above
		1<<21 | 1<<22 | 1<<24
	// magic, owner and group UUIDs, entry count, flags.
	diagFilesecHeader = 4 + 16 + 16 + 4 + 4
	diagACESize       = 16 + 4 + 4
)

type diagAttrList struct {
	bitmapCount uint16
	reserved    uint16
	commonAttr  uint32
	volAttr     uint32
	dirAttr     uint32
	fileAttr    uint32
	forkAttr    uint32
}

// diagFdACL returns nil when nothing in the file's ACL takes access away, and
// an error when something does, which refuses a file the account does not own.
func diagFdACL(fd int) ([]byte, error) {
	list := diagAttrList{bitmapCount: 5, commonAttr: diagAttrExtendedSecurity}
	buf := make([]byte, 64<<10)
	_, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, uintptr(fd),
		uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
	if errno == unix.ENOTSUP || errno == unix.EINVAL {
		// the filesystem keeps no ACLs
		return nil, nil
	}
	if errno != 0 {
		return nil, errno
	}
	return nil, diagFilesecDenies(buf)
}

// diagFilesecDenies reads the reply of fgetattrlist: its length, then the
// offset and size of the security blob. A reply that cannot be parsed is
// refused.
func diagFilesecDenies(reply []byte) error {
	bad := errors.New("the file's ACL cannot be read")
	if len(reply) < 12 {
		return bad
	}
	le := binary.LittleEndian
	start := 4 + int(int32(le.Uint32(reply[4:])))
	size := int(le.Uint32(reply[8:]))
	if size == 0 {
		return nil
	}
	if start < 12 || size < diagFilesecHeader || start > len(reply)-size {
		return bad
	}
	sec := reply[start : start+size]
	if le.Uint32(sec) != diagFilesecMagic {
		return bad
	}
	count := le.Uint32(sec[36:])
	if count == diagFilesecNoACL {
		return nil
	}
	if int64(count) > int64((size-diagFilesecHeader)/diagACESize) {
		return bad
	}
	for i := range int(count) {
		ace := sec[diagFilesecHeader+i*diagACESize:]
		if le.Uint32(ace[16:])&diagACEKindMask == diagACEDeny && le.Uint32(ace[20:])&diagACEReadBits != 0 {
			return errors.New("the file's ACL denies reading")
		}
	}
	return nil
}

// diagACLGrants is not reached: diagFdACL returns no ACL to apply.
func diagACLGrants([]byte, uint32, uint32, []uint32, uint32) bool { return false }
