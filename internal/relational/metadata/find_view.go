package metadata

import (
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// FindView returns the stored view of md named name, compared
// case-insensitively, or nil when there is none.
func FindView(md *recordlayer.RecordMetaData, name string) *metadatapb.PView {
	for _, v := range md.Views() {
		if unicode15.EqualFold(v.GetName(), name) {
			return v
		}
	}
	return nil
}
