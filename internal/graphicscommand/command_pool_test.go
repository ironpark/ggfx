package graphicscommand

import (
	"testing"

	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

func TestDrawCommandPoolsCapAndTrim(t *testing.T) {
	var qp drawQuadsCommandPool
	for range pooledDrawCommands + 32 {
		c := &drawQuadsCommand{
			dstRegions: make([]graphicsdriver.QuadDstRegion, 4, pooledDstRegions+1),
		}
		qp.put(c)
	}
	if len(qp.pool) != pooledDrawCommands {
		t.Fatalf("drawQuadsCommandPool len = %d, want %d", len(qp.pool), pooledDrawCommands)
	}
	if got := cap(qp.pool[0].dstRegions); got != 0 {
		t.Fatalf("oversized quad dstRegions survived put: cap=%d", got)
	}
	qp.trim()
	if len(qp.pool) != 0 || cap(qp.pool) != 0 {
		t.Fatalf("drawQuadsCommandPool not cleared by trim: len=%d cap=%d", len(qp.pool), cap(qp.pool))
	}

	var tp drawTrianglesCommandPool
	for range pooledDrawCommands + 32 {
		c := &drawTrianglesCommand{
			dstRegions: make([]graphicsdriver.DstRegion, 4, pooledDstRegions+1),
		}
		tp.put(c)
	}
	if len(tp.pool) != pooledDrawCommands {
		t.Fatalf("drawTrianglesCommandPool len = %d, want %d", len(tp.pool), pooledDrawCommands)
	}
	if got := cap(tp.pool[0].dstRegions); got != 0 {
		t.Fatalf("oversized triangle dstRegions survived put: cap=%d", got)
	}
	tp.trim()
	if len(tp.pool) != 0 || cap(tp.pool) != 0 {
		t.Fatalf("drawTrianglesCommandPool not cleared by trim: len=%d cap=%d", len(tp.pool), cap(tp.pool))
	}
}
