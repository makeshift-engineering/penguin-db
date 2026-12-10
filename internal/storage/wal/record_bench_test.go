package wal

import (
	"fmt"
	"testing"

	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
)

// BenchmarkRecordMarshal measures encoding one WAL frame (CRC32 included).
func BenchmarkRecordMarshal(b *testing.B) {
	for _, size := range benchutil.ValueSizes {
		b.Run(fmt.Sprintf("value=%d", size), func(b *testing.B) {
			rec := &Record{Opcode: OpcodePut, Key: benchutil.Key(1), Value: benchutil.NewValues(size, 1).Next()}
			b.SetBytes(int64(benchutil.KeySize + size))
			for b.Loop() {
				if _, err := rec.Marshal(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
