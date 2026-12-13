package bulk

import (
	"sync"
	"sync/atomic"
	"time"
)

const maxRetainedSlotCap = 4096

type batchSlot struct {
	items           []preparedOp
	keys            []string
	keySet          map[string]struct{}
	latestEventTime time.Time
	byteSize        int64
	hasBarrier      bool
}

func newBatchSlot(capHint int) *batchSlot {
	c := min(max(capHint, 16), maxRetainedSlotCap)
	return &batchSlot{
		items:  make([]preparedOp, 0, c),
		keys:   make([]string, 0, c),
		keySet: make(map[string]struct{}, c),
	}
}

func (s *batchSlot) add(op preparedOp, evTime time.Time) {
	s.items = append(s.items, op)
	s.byteSize += op.estBytes
	if evTime.After(s.latestEventTime) {
		s.latestEventTime = evTime
	}
	if op.orderingKey == "" {
		s.hasBarrier = true
		return
	}
	if _, dup := s.keySet[op.orderingKey]; !dup {
		s.keySet[op.orderingKey] = struct{}{}
		s.keys = append(s.keys, op.orderingKey)
	}
}

func (s *batchSlot) reset(maxCap int) {
	retainCap := min(max(maxCap, 64), maxRetainedSlotCap)
	clear(s.items)
	if cap(s.items) > retainCap {
		s.items = make([]preparedOp, 0, retainCap)
	} else {
		s.items = s.items[:0]
	}
	clear(s.keys)
	if cap(s.keys) > retainCap {
		s.keys = make([]string, 0, retainCap)
	} else {
		s.keys = s.keys[:0]
	}
	if len(s.keySet) > retainCap {
		s.keySet = make(map[string]struct{}, retainCap)
	} else {
		clear(s.keySet)
	}
	s.latestEventTime = time.Time{}
	s.byteSize = 0
	s.hasBarrier = false
}

type pendingAckEntry struct {
	ackFn    func()
	commitFn func()
	done     bool
	failed   bool
}

type bulkPipeline struct {
	cond                 *sync.Cond
	activeKeys           map[string]struct{}
	pendingAcks          []*pendingAckEntry
	freeSlots            []*batchSlot
	fatalErr             any
	slotWaitTotal        atomic.Uint64
	keyConflictWaitTotal atomic.Uint64
	mu                   sync.Mutex
	maxInFlight          int
	maxPendingAcks       int
	inFlight             int
	barrierInFlight      int
	mapping              int
	acking               bool
	canceled             bool
}

func newBulkPipeline(maxInFlight, slotCap int) *bulkPipeline {
	inFlightCap := max(maxInFlight, 1)
	p := &bulkPipeline{
		maxInFlight:    inFlightCap,
		maxPendingAcks: max(inFlightCap*2, 2),
		activeKeys:     make(map[string]struct{}, max(slotCap, 64)),
		freeSlots:      make([]*batchSlot, 0, inFlightCap+1),
	}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *bulkPipeline) hasPendingBackpressureLocked() bool {
	return len(p.pendingAcks) >= p.maxPendingAcks
}

func (p *bulkPipeline) atCapacityLocked() bool {
	return p.inFlight >= p.maxInFlight || p.hasPendingBackpressureLocked()
}

func (p *bulkPipeline) wake() {
	p.mu.Lock()
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *bulkPipeline) inFlightCount() int {
	p.mu.Lock()
	n := p.inFlight
	p.mu.Unlock()
	return n
}

func (p *bulkPipeline) pendingCount() int {
	p.mu.Lock()
	n := len(p.pendingAcks)
	p.mu.Unlock()
	return n
}

func (p *bulkPipeline) beginMapping(b *Bulk) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fatalErr != nil {
		if !b.IsStopping() && !b.IsClosed() {
			err := p.fatalErr
			p.fatalErr = nil
			panic(err)
		}
		return false
	}
	if p.canceled || b.IsClosed() {
		return false
	}
	p.mapping++
	return true
}

func (p *bulkPipeline) endMapping() {
	p.mu.Lock()
	if p.mapping > 0 {
		p.mapping--
	}
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *bulkPipeline) acquireSlot(b *Bulk, capHint int) (*batchSlot, bool) {
	p.mu.Lock()
	waited := false
	for p.atCapacityLocked() && p.fatalErr == nil && !p.canceled && !b.IsClosed() {
		if !waited {
			waited = true
			p.slotWaitTotal.Add(1)
		}
		p.cond.Wait()
	}
	if p.fatalErr != nil {
		if !b.IsStopping() && !b.IsClosed() {
			err := p.fatalErr
			p.fatalErr = nil
			p.mu.Unlock()
			panic(err)
		}
		p.mu.Unlock()
		return nil, false
	}
	if p.canceled || b.IsClosed() {
		p.mu.Unlock()
		return nil, false
	}
	if n := len(p.freeSlots); n > 0 {
		slot := p.freeSlots[n-1]
		p.freeSlots[n-1] = nil
		p.freeSlots = p.freeSlots[:n-1]
		p.mu.Unlock()
		return slot, true
	}
	p.mu.Unlock()
	return newBatchSlot(capHint), true
}

func (p *bulkPipeline) recycleSlot(slot *batchSlot, maxCap int) {
	if slot == nil {
		return
	}
	slot.reset(maxCap)
	p.mu.Lock()
	if len(p.freeSlots) <= p.maxInFlight {
		p.freeSlots = append(p.freeSlots, slot)
	}
	p.mu.Unlock()
}

func (p *bulkPipeline) hasConflictLocked(slot *batchSlot) bool {
	if p.barrierInFlight > 0 {
		return true
	}
	if slot.hasBarrier && p.inFlight > 0 {
		return true
	}
	if len(p.activeKeys) == 0 || len(slot.keys) == 0 {
		return false
	}
	for _, k := range slot.keys {
		if _, busy := p.activeKeys[k]; busy {
			return true
		}
	}
	return false
}

func (p *bulkPipeline) submit(b *Bulk, slot *batchSlot, ackFn, commitFn func(), releaseMapping bool) bool {
	p.mu.Lock()
	slotWaited := false
	keyWaited := false
	for (p.atCapacityLocked() || p.hasConflictLocked(slot)) &&
		p.fatalErr == nil && !p.canceled && !b.IsClosed() {
		if p.atCapacityLocked() && !slotWaited {
			slotWaited = true
			p.slotWaitTotal.Add(1)
		} else if p.hasConflictLocked(slot) && !keyWaited {
			keyWaited = true
			p.keyConflictWaitTotal.Add(1)
		}
		p.cond.Wait()
	}
	if releaseMapping && p.mapping > 0 {
		p.mapping--
	}
	if p.fatalErr != nil {
		err := p.fatalErr
		shouldPanic := !b.IsStopping() && !b.IsClosed()
		if shouldPanic {
			p.fatalErr = nil
		}
		p.cond.Broadcast()
		p.mu.Unlock()
		p.recycleSlot(slot, b.batchMessageCountLimit)
		if shouldPanic {
			panic(err)
		}
		return false
	}
	if p.canceled || b.IsClosed() {
		p.cond.Broadcast()
		p.mu.Unlock()
		p.recycleSlot(slot, b.batchMessageCountLimit)
		return false
	}

	p.inFlight++
	if slot.hasBarrier {
		p.barrierInFlight++
	}
	for _, k := range slot.keys {
		p.activeKeys[k] = struct{}{}
	}
	entry := &pendingAckEntry{ackFn: ackFn, commitFn: commitFn}
	p.pendingAcks = append(p.pendingAcks, entry)
	p.mu.Unlock()

	go p.runWorker(b, slot, entry)
	return true
}

func (p *bulkPipeline) submitEmpty(b *Bulk, ackFn, commitFn func()) {
	p.mu.Lock()
	waited := false
	for p.hasPendingBackpressureLocked() && p.fatalErr == nil && !p.canceled && !b.IsClosed() {
		if !waited {
			waited = true
			p.slotWaitTotal.Add(1)
		}
		p.cond.Wait()
	}
	if p.fatalErr != nil {
		if !b.IsStopping() && !b.IsClosed() {
			err := p.fatalErr
			p.fatalErr = nil
			p.mu.Unlock()
			panic(err)
		}
		p.mu.Unlock()
		return
	}
	if p.canceled || b.IsClosed() {
		p.mu.Unlock()
		return
	}
	entry := &pendingAckEntry{ackFn: ackFn, commitFn: commitFn, done: true}
	p.pendingAcks = append(p.pendingAcks, entry)
	if p.acking {
		p.mu.Unlock()
		return
	}
	p.acking = true
	p.mu.Unlock()
	p.drainReadyAcks(b)
}

func (p *bulkPipeline) runWorker(b *Bulk, slot *batchSlot, entry *pendingAckEntry) {
	panicVal, canceled := b.executeBatchSafe(slot.items, slot.byteSize, slot.latestEventTime)

	p.mu.Lock()
	for _, k := range slot.keys {
		delete(p.activeKeys, k)
	}
	if slot.hasBarrier && p.barrierInFlight > 0 {
		p.barrierInFlight--
	}
	p.inFlight--

	entry.done = true
	if panicVal != nil {
		entry.failed = true
		if p.fatalErr == nil {
			p.fatalErr = panicVal
		}
	} else if canceled {
		entry.failed = true
		p.canceled = true
	}

	shouldDrainAcks := false
	if !p.acking && len(p.pendingAcks) > 0 && p.pendingAcks[0].done {
		p.acking = true
		shouldDrainAcks = true
	}
	p.cond.Broadcast()
	p.mu.Unlock()

	p.recycleSlot(slot, b.batchMessageCountLimit)

	if shouldDrainAcks {
		p.drainReadyAcks(b)
	}
}

func (p *bulkPipeline) drainReadyAcks(b *Bulk) {
	for {
		p.mu.Lock()
		var ready []*pendingAckEntry
		for len(p.pendingAcks) > 0 && p.pendingAcks[0].done {
			head := p.pendingAcks[0]
			if head.failed || p.fatalErr != nil || p.canceled {
				// Stop acking strictly at the first failed/canceled batch to preserve FIFO safety.
				break
			}
			p.pendingAcks[0] = nil
			p.pendingAcks = p.pendingAcks[1:]
			ready = append(ready, head)
		}
		if len(ready) == 0 {
			p.acking = false
			p.cond.Broadcast()
			p.mu.Unlock()
			return
		}
		p.cond.Broadcast()
		p.mu.Unlock()

		for _, e := range ready {
			if e.ackFn != nil {
				e.ackFn()
			}
			if e.commitFn != nil {
				b.onBatchAcked(e.commitFn)
			}
		}
	}
}

func (p *bulkPipeline) drain(b *Bulk, checkFatal bool) {
	p.mu.Lock()
	for p.inFlight > 0 || p.mapping > 0 || p.acking {
		p.cond.Wait()
	}
	var err any
	if checkFatal && p.fatalErr != nil && !b.IsStopping() && !b.IsClosed() {
		err = p.fatalErr
		p.fatalErr = nil
	}
	p.mu.Unlock()
	if err != nil {
		panic(err)
	}
}

func (p *bulkPipeline) drainErr() any {
	p.mu.Lock()
	for p.inFlight > 0 || p.mapping > 0 || p.acking {
		p.cond.Wait()
	}
	err := p.fatalErr
	p.fatalErr = nil
	p.mu.Unlock()
	return err
}

func (p *bulkPipeline) cancel() {
	p.mu.Lock()
	p.canceled = true
	p.cond.Broadcast()
	p.mu.Unlock()
}
