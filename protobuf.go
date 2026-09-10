// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"google.golang.org/protobuf/encoding/protowire"
)

func metadataField(raw []byte, number protowire.Number, expected protowire.Type) ([]byte, bool, bool) {
	var value []byte
	found, valid := false, true
	parsed := fields(raw, func(n protowire.Number, kind protowire.Type, b []byte) {
		if n != number {
			return
		}
		if found || kind != expected {
			valid = false
		}
		found, value = true, b
	})
	return value, found, parsed && valid
}

func optionalMetadataNumber(raw []byte, number protowire.Number) (uint64, bool, bool) {
	value, found, valid := metadataField(raw, number, protowire.VarintType)
	if !valid || !found {
		return 0, found, valid
	}
	n, used := protowire.ConsumeVarint(value)
	return n, true, used >= 0
}

func metadataNumber(raw []byte, number protowire.Number) (uint64, bool) {
	n, found, valid := optionalMetadataNumber(raw, number)
	return n, found && valid
}

func metadataBytes(raw []byte, number protowire.Number) ([]byte, bool) {
	value, found, valid := metadataField(raw, number, protowire.BytesType)
	if !valid || !found {
		return nil, false
	}
	value, used := protowire.ConsumeBytes(value)
	return value, used >= 0
}
