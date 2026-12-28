package utils

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

const (
	hostedInstanceIDDomain = "open-cluster-management.io/addon-instance/v1\x00"
	hostedInstanceIDLength = 20
)

// HostedInstanceID returns a stable identifier for one ManagedClusterAddOn, used to name its resources on the
// hosting cluster. It is the first 20 hex characters of a SHA-256 over a versioned domain and the
// length-delimited managed cluster and addon names, so ambiguous pairs such as ("a", "bc") and ("ab", "c")
// produce different IDs.
func HostedInstanceID(managedClusterName, addonName string) string {
	h := sha256.New()
	h.Write([]byte(hostedInstanceIDDomain))
	for _, v := range []string{managedClusterName, addonName} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(v)))
		h.Write(length[:])
		h.Write([]byte(v))
	}
	return hex.EncodeToString(h.Sum(nil))[:hostedInstanceIDLength]
}
