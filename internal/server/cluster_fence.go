package server

import (
	"crypto/sha256"
	"encoding/hex"
)

const predecessorHeader = "X-Curral-Predecessor"

// A fenced boot's public 128-bit ID commits to a private random nonce.
// Readiness discloses only the previous boot's nonce, never its own.
func fencedInstance(worker, revision, nonce string) string {
	sum := sha256.Sum256([]byte("curral-worker-fence-v1\x00" + worker + "\x00" + revision + "\x00" + nonce))
	return hex.EncodeToString(sum[:16])
}

func (r *gatewayProbe) provesExit(pin clusterReady) bool {
	return r.ready.Version == pin.Version && r.ready.WorkerID == pin.WorkerID &&
		r.ready.Revision == pin.Revision && r.ready.InstanceID != pin.InstanceID &&
		quotaHex(r.predecessor, 64) && fencedInstance(pin.WorkerID, pin.Revision, r.predecessor) == pin.InstanceID
}
