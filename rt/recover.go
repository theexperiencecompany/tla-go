package rt

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// trapped reads the state graph the workers wrote and returns, for the first
// Recoverable rule that has one, the states from which no run without
// failures or outside help reaches a state where the rule holds.
func trapped(dir string, m *Model) (rule string, keys map[uint64]bool, err error) {
	files, err := filepath.Glob(filepath.Join(dir, "graph-*"))
	if err != nil {
		return "", nil, err
	}
	index := map[uint64]int32{}
	var ids []uint64
	id := func(k uint64) int32 {
		i, ok := index[k]
		if !ok {
			i = int32(len(ids))
			index[k] = i
			ids = append(ids, k)
		}
		return i
	}
	type edge struct{ to, from int32 }
	var edges []edge
	holds := map[int32]uint64{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return "", nil, fmt.Errorf("read the state graph: %w", err)
		}
		for ; len(data) >= recSize; data = data[recSize:] {
			a, b := binary.LittleEndian.Uint64(data[1:]), binary.LittleEndian.Uint64(data[9:])
			if data[0] == recEdge {
				edges = append(edges, edge{id(b), id(a)})
			} else if b != 0 {
				holds[id(a)] = b
			} else {
				id(a)
			}
		}
	}
	slices.SortFunc(edges, func(x, y edge) int { return int(x.to) - int(y.to) })
	begin := make([]int32, len(ids)+1)
	for _, e := range edges {
		begin[e.to+1]++
	}
	for i := range ids {
		begin[i+1] += begin[i]
	}
	bit := uint64(1)
	for _, r := range m.Rules {
		if !r.Recoverable {
			continue
		}
		ok := make([]bool, len(ids))
		var queue []int32
		for i, h := range holds {
			if h&bit != 0 {
				ok[i] = true
				queue = append(queue, i)
			}
		}
		for len(queue) > 0 {
			i := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			for _, e := range edges[begin[i]:begin[i+1]] {
				if !ok[e.from] {
					ok[e.from] = true
					queue = append(queue, e.from)
				}
			}
		}
		if slices.Contains(ok, false) {
			keys = map[uint64]bool{}
			for i, k := range ids {
				if !ok[i] {
					keys[k] = true
				}
			}
			return r.Name, keys, nil
		}
		bit <<= 1
	}
	return "", nil, nil
}
