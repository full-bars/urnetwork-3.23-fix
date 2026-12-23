package connect

import "testing"

func TestMessagePoolCountsOnlyFullShardDrops(t *testing.T) {
	pool := newMessagePool(64, 1)
	buffers := make([][]byte, pool.shardCount*2)
	for i := range buffers {
		buffers[i] = pool.Get()
	}
	for _, buf := range buffers {
		pool.Put(buf)
	}
	for _, shard := range pool.shards {
		if shard.count != 1 || shard.dropped != 1 {
			t.Fatalf("kept %d dropped %d", shard.count, shard.dropped)
		}
	}
}
