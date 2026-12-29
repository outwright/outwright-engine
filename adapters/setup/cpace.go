// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"

	"github.com/cloudflare/circl/group"
)

// The confirmation code is never sent: the two devices run CPace (draft-irtf-cfrg-cpace) over
// ristretto255 with SHA-512, keyed by the code and bound to the Noise session's handshake hash, and
// each proves it holds the same key with a tag (the setup file's format, "The confirmation code"). A device
// that does not know the code gets one guess, and nothing on the wire lets the code be guessed
// offline; a relay between two sessions has two different handshake hashes, so neither side's key
// is the other's.

const (
	cpaceSuite = "CPaceRistretto255"
	// cpaceDST is the hash to the curve's domain separation tag.
	cpaceDST = "OWSETUP-CPace-ristretto255-v2"
	// shareSize is a ristretto255 element's encoding.
	shareSize = 32
	// tagSize is a confirmation tag's length: HMAC-SHA-512 cut to 32 octets.
	tagSize = 32
)

// codeKey is one side's CPace run for a code and a session: its secret scalar and the share it sends.
type codeKey struct {
	y     group.Scalar
	share []byte
	sid   []byte
}

// newCodeKey starts one side's run: the generator from the code and the session's handshake hash,
// a random non-zero scalar, and the share.
func newCodeKey(code string, sid []byte) (*codeKey, error) {
	g := group.Ristretto255.HashToElement(lengthValues([]byte(cpaceSuite), []byte(code), sid), []byte(cpaceDST))
	y := group.Ristretto255.RandomNonZeroScalar(rand.Reader)
	share, err := group.Ristretto255.NewElement().Mul(g, y).MarshalBinary()
	if err != nil || len(share) != shareSize {
		return nil, ErrMalformed
	}
	return &codeKey{y: y, share: share, sid: append([]byte(nil), sid...)}, nil
}

// key is the session's key from the other side's share: the sending side's share first, the
// receiving side's second, as both sides order them. A share that is not an element, or is the
// identity, is ErrMalformed.
func (k *codeKey) key(peer, senderShare, receiverShare []byte) ([]byte, error) {
	if len(peer) != shareSize {
		return nil, ErrMalformed
	}
	other := group.Ristretto255.NewElement()
	if other.UnmarshalBinary(peer) != nil || other.IsIdentity() {
		return nil, ErrMalformed
	}
	shared := group.Ristretto255.NewElement().Mul(other, k.y)
	if shared.IsIdentity() {
		return nil, ErrMalformed
	}
	point, err := shared.MarshalBinary()
	if err != nil {
		return nil, ErrMalformed
	}
	sum := sha512.Sum512(lengthValues([]byte(cpaceSuite+"_ISK"), k.sid, point, senderShare, receiverShare))
	return sum[:], nil
}

// confirmTag is the tag a side shows it holds the key with: who is "sender" or "receiver".
func confirmTag(key []byte, who string, senderShare, receiverShare []byte) []byte {
	mac := hmac.New(sha512.New, key)
	mac.Write(lengthValues([]byte(who), senderShare, receiverShare))
	return mac.Sum(nil)[:tagSize]
}

// lengthValues is each value after its length, 4 octets big-endian.
func lengthValues(values ...[]byte) []byte {
	var out []byte
	for _, v := range values {
		out = binary.BigEndian.AppendUint32(out, uint32(len(v)))
		out = append(out, v...)
	}
	return out
}
