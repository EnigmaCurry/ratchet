package llm

// jobHeap is a min-heap ordered by (priority, fairTag, arrival) implementing
// Start-Time Fair Queueing (SFQ) across tenants within each priority tier.
type jobHeap []*job

func (h jobHeap) Len() int { return len(h) }

func (h jobHeap) Less(i, j int) bool {
	if h[i].priority != h[j].priority {
		return h[i].priority < h[j].priority
	}
	if h[i].fairTag != h[j].fairTag {
		return h[i].fairTag < h[j].fairTag
	}
	return h[i].arrival < h[j].arrival
}

func (h jobHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

func (h *jobHeap) Push(x any) { *h = append(*h, x.(*job)) }

func (h *jobHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return it
}

// heapPush/heapPop avoid importing container/heap at call sites.
func heapPush(h *jobHeap, j *job) {
	h.Push(j)
	up(*h, h.Len()-1)
}

func heapPop(h *jobHeap) *job {
	n := h.Len()
	h.Swap(0, n-1)
	down(*h, 0, n-1)
	return h.Pop().(*job)
}

func up(h jobHeap, i int) {
	for {
		p := (i - 1) / 2
		if i == p || !h.Less(i, p) {
			break
		}
		h.Swap(i, p)
		i = p
	}
}

func down(h jobHeap, i0, n int) {
	for {
		l := 2*i0 + 1
		if l >= n || l < 0 {
			break
		}
		j := l
		if r := l + 1; r < n && h.Less(r, l) {
			j = r
		}
		if !h.Less(j, i0) {
			break
		}
		h.Swap(i0, j)
		i0 = j
	}
}
