package main

// cacheExpiryHeap indexes each live cache entry exactly once. Updates and
// removals use the stored index, keeping expiry metadata bounded by cache size.
type cacheExpiryHeap []*cacheItem

func (h cacheExpiryHeap) Len() int { return len(h) }

func (h cacheExpiryHeap) Less(i, j int) bool {
	return h[i].expiresAt.Before(h[j].expiresAt)
}

func (h cacheExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *cacheExpiryHeap) Push(value any) {
	item := value.(*cacheItem)
	item.index = len(*h)
	*h = append(*h, item)
}

func (h *cacheExpiryHeap) Pop() any {
	last := len(*h) - 1
	item := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	item.index = -1
	return item
}
