package couchbase

import (
	"time"

	"github.com/couchbase/gocbcore/v10"
)

// Event represents a Couchbase DCP mutation, deletion, or expiration event.
type Event struct {
	ScopeName      string
	CollectionName string
	EventTime      time.Time
	Key            []byte
	Value          []byte
	Cas            uint64
	SeqNo          uint64
	RevNo          uint64
	VbUuid         gocbcore.VbUUID
	VbID           uint16
	IsDeleted      bool
	IsExpired      bool
	IsMutated      bool
}

// EventParams carries all metadata fields for constructing an Event.
type EventParams struct {
	ScopeName      string
	CollectionName string
	EventTime      time.Time
	Key            []byte
	Value          []byte
	Cas            uint64
	SeqNo          uint64
	RevNo          uint64
	VbUuid         gocbcore.VbUUID
	VbID           uint16
}

func NewDeleteEvent(
	key []byte, value []byte, collectionName string, eventTime time.Time, cas uint64, vbID uint16,
) Event {
	return Event{
		Key:            key,
		Value:          value,
		IsDeleted:      true,
		CollectionName: collectionName,
		EventTime:      eventTime,
		Cas:            cas,
		VbID:           vbID,
	}
}

func NewExpireEvent(
	key []byte, value []byte, collectionName string, eventTime time.Time, cas uint64, vbID uint16,
) Event {
	return Event{
		Key:            key,
		Value:          value,
		IsExpired:      true,
		CollectionName: collectionName,
		EventTime:      eventTime,
		Cas:            cas,
		VbID:           vbID,
	}
}

func NewMutateEvent(
	key []byte, value []byte, collectionName string, eventTime time.Time, cas uint64, vbID uint16,
) Event {
	return Event{
		Key:            key,
		Value:          value,
		IsMutated:      true,
		CollectionName: collectionName,
		EventTime:      eventTime,
		Cas:            cas,
		VbID:           vbID,
	}
}

func NewDeleteEventWithParams(p EventParams) Event {
	return Event{
		ScopeName:      p.ScopeName,
		CollectionName: p.CollectionName,
		EventTime:      p.EventTime,
		Key:            p.Key,
		Value:          p.Value,
		Cas:            p.Cas,
		SeqNo:          p.SeqNo,
		RevNo:          p.RevNo,
		VbUuid:         p.VbUuid,
		VbID:           p.VbID,
		IsDeleted:      true,
	}
}

func NewExpireEventWithParams(p EventParams) Event {
	return Event{
		ScopeName:      p.ScopeName,
		CollectionName: p.CollectionName,
		EventTime:      p.EventTime,
		Key:            p.Key,
		Value:          p.Value,
		Cas:            p.Cas,
		SeqNo:          p.SeqNo,
		RevNo:          p.RevNo,
		VbUuid:         p.VbUuid,
		VbID:           p.VbID,
		IsExpired:      true,
	}
}

func NewMutateEventWithParams(p EventParams) Event {
	return Event{
		ScopeName:      p.ScopeName,
		CollectionName: p.CollectionName,
		EventTime:      p.EventTime,
		Key:            p.Key,
		Value:          p.Value,
		Cas:            p.Cas,
		SeqNo:          p.SeqNo,
		RevNo:          p.RevNo,
		VbUuid:         p.VbUuid,
		VbID:           p.VbID,
		IsMutated:      true,
	}
}
