//go:build security

package acl

import (
	"testing"

	"github.com/juicedata/juicefs/pkg/securitytest"
)

var aclKnownIssues []securitytest.KnownIssue

// FuzzACLRulePermissionsAndRoundTrip fuzzes POSIX ACL Rule serialization,
// mode synchronization, default-ACL inheritance, and CanAccess mask invariants.
func FuzzACLRulePermissionsAndRoundTrip(f *testing.F) {
	f.Add(uint16(7), uint16(5), uint16(4), uint16(0), uint32(1000), uint16(7), uint32(2000), uint16(6), uint32(1000), uint32(2000), uint8(4))
	f.Add(uint16(7), uint16(7), uint16(0), uint16(0), uint32(1001), uint16(7), uint32(2001), uint16(7), uint32(1001), uint32(2001), uint8(2))
	f.Add(uint16(0), uint16(7), uint16(7), uint16(7), uint32(500), uint16(7), uint32(600), uint16(7), uint32(0), uint32(0), uint8(1))

	f.Fuzz(func(t *testing.T, owner, group, mask, other uint16,
		namedUID uint32, namedUPerm uint16, namedGID uint32, namedGPerm uint16,
		callerUID, callerGID uint32, reqMask uint8) {

		reqMask &= 7
		securitytest.Run(t, aclKnownIssues, func() {
			r := &Rule{
				Owner:       owner & 7,
				Group:       group & 7,
				Mask:        mask & 7,
				Other:       other & 7,
				NamedUsers:  Entries{{Id: namedUID, Perm: namedUPerm & 7}},
				NamedGroups: Entries{{Id: namedGID, Perm: namedGPerm & 7}},
			}

			// 1. Encode -> Decode must round-trip losslessly with identical checksum.
			encoded := r.Encode()
			decoded := &Rule{}
			decoded.Decode(encoded)
			if !r.IsEqual(decoded) {
				securitytest.Violatef("ACL Rule Encode/Decode mismatch: got %+v, want %+v", decoded, r)
			}
			if r.Checksum() != decoded.Checksum() {
				securitytest.Violatef("ACL Rule checksum mismatch after round-trip")
			}

			// 2. POSIX.1e mask invariant: when Mask == 0 and caller is not file owner
			// (fUid=0), neither NamedUsers nor Group/NamedGroups may grant non-zero access,
			// even if their individual entry permission is 7 (rwx) and Other is 7!
			const fileOwnerUID uint32 = 0
			const fileOwnerGID uint32 = 100
			if r.Mask == 0 && reqMask != 0 && callerUID != fileOwnerUID {
				matchedClass := callerUID == namedUID || callerGID == fileOwnerGID || callerGID == namedGID
				if matchedClass && r.CanAccess(callerUID, []uint32{callerGID}, fileOwnerUID, fileOwnerGID, reqMask) {
					securitytest.Violatef(
						"ACL Mask=0 failed to block non-owner access (caller=%d:%d namedU=%d namedG=%d req=%o rule=%s)",
						callerUID, callerGID, namedUID, namedGID, reqMask, r.String())
				}
			}

			// 3. Owner entry Precedence: if callerUID == fileOwnerUID and Owner == 0,
			// access must be denied even if caller is also in NamedUsers or Group with rwx.
			if callerUID == fileOwnerUID && r.Owner == 0 && reqMask != 0 {
				if r.CanAccess(callerUID, []uint32{callerGID, namedGID}, fileOwnerUID, fileOwnerGID, reqMask) {
					securitytest.Violatef("ACL Owner=0 failed to block file owner access")
				}
			}

			// 4. ChildAccessACL intersection: inherited Owner/Mask/Other bits must never
			// exceed the creation mode bits.
			createMode := uint16(0640)
			child := r.ChildAccessACL(createMode)
			if child.Owner&^((createMode>>6)&7) != 0 ||
				child.Mask&^((createMode>>3)&7) != 0 ||
				child.Other&^(createMode&7) != 0 {
				securitytest.Violatef("ChildAccessACL granted bits beyond createMode %o: %s", createMode, child.String())
			}

			// 5. SetMode -> GetMode consistency on low 9 permission bits.
			dup := r.Dup()
			dup.SetMode(createMode)
			if got := dup.GetMode(); got != createMode {
				securitytest.Violatef("SetMode(%04o) followed by GetMode() = %04o", createMode, got)
			}
		})
	})
}
