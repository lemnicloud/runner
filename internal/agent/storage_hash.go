package agent

import (
	storagev1 "angelcloud/backend/api/storage/v1"
	"crypto/sha256"
	"encoding/hex"
	"google.golang.org/protobuf/proto"
)

func storageRevision(p *storagev1.PolicyState) string {
	raw, _ := proto.MarshalOptions{Deterministic: true}.Marshal(p)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
