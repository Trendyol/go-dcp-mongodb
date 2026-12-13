package couchbase

import (
	"testing"
	"time"

	"github.com/couchbase/gocbcore/v10"
	"github.com/stretchr/testify/assert"
)

func TestLegacyEventConstructors(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)

	mut := NewMutateEvent([]byte("k1"), []byte(`{"a":1}`), "col", now, 10, 2)
	assert.True(t, mut.IsMutated)
	assert.False(t, mut.IsDeleted)
	assert.False(t, mut.IsExpired)
	assert.Equal(t, []byte("k1"), mut.Key)
	assert.Equal(t, []byte(`{"a":1}`), mut.Value)
	assert.Equal(t, "col", mut.CollectionName)
	assert.Equal(t, now, mut.EventTime)
	assert.Equal(t, uint64(10), mut.Cas)
	assert.Equal(t, uint16(2), mut.VbID)

	del := NewDeleteEvent([]byte("k2"), nil, "col", now, 11, 3)
	assert.True(t, del.IsDeleted)
	assert.False(t, del.IsMutated)
	assert.Equal(t, uint16(3), del.VbID)

	exp := NewExpireEvent([]byte("k3"), nil, "col", now, 12, 4)
	assert.True(t, exp.IsExpired)
	assert.False(t, exp.IsDeleted)
	assert.Equal(t, uint16(4), exp.VbID)
}

func TestEventConstructorsWithParams(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	params := EventParams{
		ScopeName:      "shop",
		CollectionName: "orders",
		EventTime:      now,
		Key:            []byte("ord-1"),
		Value:          []byte(`{"total":42}`),
		Cas:            99,
		SeqNo:          1234,
		RevNo:          5,
		VbUuid:         gocbcore.VbUUID(777),
		VbID:           16,
	}

	m := NewMutateEventWithParams(params)
	assert.True(t, m.IsMutated)
	assert.Equal(t, "shop", m.ScopeName)
	assert.Equal(t, "orders", m.CollectionName)
	assert.Equal(t, uint64(1234), m.SeqNo)
	assert.Equal(t, uint64(5), m.RevNo)
	assert.Equal(t, gocbcore.VbUUID(777), m.VbUuid)

	d := NewDeleteEventWithParams(params)
	assert.True(t, d.IsDeleted)
	assert.Equal(t, "shop", d.ScopeName)

	e := NewExpireEventWithParams(params)
	assert.True(t, e.IsExpired)
	assert.Equal(t, "orders", e.CollectionName)
}
