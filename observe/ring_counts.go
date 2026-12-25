package observe

// RingCounts is the accounting of a bounded evidence tail. Frames and Dropped only grow,
// also when the tail is cleared.
type RingCounts struct {
	Frames  uint64
	Dropped uint64
	// Entries is what the tail holds now, Capacity what it can hold.
	Entries  int
	Capacity int
}

// ringCounter counts the writes of a tail. The mutex of the tail protects it.
type ringCounter struct {
	frames  uint64
	dropped uint64
}

func (c *ringCounter) wrote(overwrites bool) {
	c.frames++
	if overwrites {
		c.dropped++
	}
}

// Counts returns the accounting of the console tail.
func (r *ConsoleRingBuffer) Counts() RingCounts {
	entries, capacity := r.Len(), r.Cap()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return RingCounts{Frames: r.frames, Dropped: r.dropped, Entries: entries, Capacity: capacity}
}

// Counts returns the accounting of the network tail.
func (r *NetworkRingBuffer) Counts() RingCounts {
	entries, capacity := r.Len(), r.Capacity()
	r.mu.Lock()
	defer r.mu.Unlock()
	return RingCounts{Frames: r.frames, Dropped: r.dropped, Entries: entries, Capacity: capacity}
}
