package jsregexp

import "testing"

func TestLookbehindNodeAnalysis(t *testing.T) {
	for _, negative := range []bool{false, true} {
		n := &LookbehindNode{Negative: negative, Body: &SeqNode{Items: []Node{
			&GroupNode{CaptureIndex: 2, Body: &LiteralNode{CP: 'a'}},
			&LookaheadNode{Body: &GroupNode{CaptureIndex: 4, Body: &EmptyNode{}}},
		}}}
		if got := minNodeWidth(n); got != 0 {
			t.Errorf("negative=%v: width = %d, want 0", negative, got)
		}
		if first, last := captureRange(n); first != 2 || last != 4 {
			t.Errorf("negative=%v: captureRange = (%d, %d), want (2, 4)", negative, first, last)
		}
	}
}
