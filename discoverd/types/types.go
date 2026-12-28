package types

// A server that is in raft sends these headers with each answer: the servers that are in raft, and
// the index of its log, which says which of two lists is newer.
const (
	PeersHeader = "Discoverd-Peers"
	IndexHeader = "Discoverd-Index"
)

type TargetLogIndex struct {
	LastIndex uint64 `json:"last_index"`
}

type RaftLeader struct {
	Host string `json:"host"`
}
