package server

import "sync"

const (
	defaultRingMaxItems = 512
	defaultRingMaxBytes = 16 * 1024 * 1024
)

type ringFrame struct {
	Seq  uint64
	Data []byte
}

// acpRingBuffer keeps the most recent server->client ACP JSON-RPC frames in memory
// so brief disconnects during the grace period can replay without dropping tokens.
type acpRingBuffer struct {
	mu       sync.Mutex
	maxItems int
	maxBytes int
	curBytes int
	nextSeq  uint64
	items    []ringFrame
}

func newACPRingBuffer(maxItems, maxBytes int) *acpRingBuffer {
	if maxItems <= 0 {
		maxItems = defaultRingMaxItems
	}
	if maxBytes <= 0 {
		maxBytes = defaultRingMaxBytes
	}
	return &acpRingBuffer{
		maxItems: maxItems,
		maxBytes: maxBytes,
		nextSeq:  1,
	}
}

func (r *acpRingBuffer) Push(raw []byte) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	seq := r.nextSeq
	r.nextSeq++

	// If a single frame exceeds maxBytes, clear buffer (don't store it, record gap via nextSeq).
	if len(raw) > r.maxBytes {
		r.items = nil
		r.curBytes = 0
		return seq
	}
	cp := append([]byte(nil), raw...)
	r.items = append(r.items, ringFrame{Seq: seq, Data: cp})
	r.curBytes += len(cp)
	for len(r.items) > r.maxItems || r.curBytes > r.maxBytes {
		r.curBytes -= len(r.items[0].Data)
		r.items = r.items[1:]
	}
	return seq
}

func (r *acpRingBuffer) LatestSeq() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.nextSeq - 1
}

// Since returns all buffered frames with Seq > lastSeq.
// gap is true when some frames strictly between lastSeq and the earliest buffered frame were evicted.
func (r *acpRingBuffer) Since(lastSeq uint64) ([]ringFrame, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	latest := r.nextSeq - 1
	if lastSeq >= latest {
		return nil, false
	}
	if len(r.items) == 0 {
		return nil, true
	}
	gap := r.items[0].Seq > lastSeq+1
	var out []ringFrame
	for _, it := range r.items {
		if it.Seq > lastSeq {
			out = append(out, ringFrame{Seq: it.Seq, Data: it.Data})
		}
	}
	return out, gap
}
