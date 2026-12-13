package dcpmongodb

import (
	"github.com/Trendyol/go-dcp-mongodb/mongodb/bulk"
)

// DcpEventHandler coordinates synchronous MongoDB batch draining and checkpoint commits
// across Couchbase DCP rebalance and stream lifecycle transitions.
type DcpEventHandler struct {
	bulk     *bulk.Bulk
	isFinite bool
}

func (h *DcpEventHandler) BeforeRebalanceStart() {
	if h == nil || h.bulk == nil {
		return
	}
	h.bulk.Drain()
	h.bulk.FlushPendingCommit()
}

func (h *DcpEventHandler) AfterRebalanceStart() {
}

func (h *DcpEventHandler) BeforeRebalanceEnd() {
	if h == nil || h.bulk == nil {
		return
	}
	h.bulk.Drain()
	h.bulk.FlushPendingCommit()
}

func (h *DcpEventHandler) AfterRebalanceEnd() {
}

func (h *DcpEventHandler) BeforeStreamStart() {
	if h == nil || h.bulk == nil {
		return
	}
	h.bulk.PrepareEndRebalancing()
}

func (h *DcpEventHandler) AfterStreamStart() {
}

func (h *DcpEventHandler) BeforeStreamStop() {
	if h == nil || h.bulk == nil {
		return
	}
	h.bulk.Drain()
	h.bulk.FlushPendingCommit()
	if !h.isFinite {
		h.bulk.PrepareStartRebalancing()
	}
}

func (h *DcpEventHandler) AfterStreamStop() {
}
