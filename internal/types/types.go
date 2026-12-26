// Package types holds the coordinator's request and row types.
package types

// Element is a push request body. Value may be empty; it is base64 on the wire.
type Element struct {
	Key   string `json:"key"`
	Value []byte `json:"value"`
}

// PushBatchRequest is a push_batch request body.
type PushBatchRequest struct {
	Key    string   `json:"key"`
	Values [][]byte `json:"values"`
}

// QueueRow is one row of the placement table, served by GET /queues.
type QueueRow struct {
	Queue    string `json:"queue"`
	Broker   string `json:"broker"`
	IsMaster bool   `json:"is_master"`
}
