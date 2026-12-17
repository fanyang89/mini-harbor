package edgeauth

import "time"

// Stats contains only site-level aggregates. No client or repository data.
type Stats struct {
	Since          time.Time `json:"since"`
	Hits           uint64    `json:"hits"`
	Misses         uint64    `json:"misses"`
	OriginBytes    uint64    `json:"originBytes"`
	SavedBytes     uint64    `json:"savedBytes"`
	DiskTotal      uint64    `json:"diskTotal"`
	DiskUsed       uint64    `json:"diskUsed"`
	BytesPerSecond int       `json:"bytesPerSecond"`
}
