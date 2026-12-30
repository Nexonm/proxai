package awgserver

import (
	"bytes"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

func outboundPacket() *stack.PacketBuffer {
	var data buffer.Buffer
	data.Append(buffer.NewViewWithData(bytes.Repeat([]byte{0xab}, 700)))
	data.Append(buffer.NewViewWithData(bytes.Repeat([]byte{0xcd}, 600)))
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{ReserveHeaderBytes: 80, Payload: data})
	copy(pkt.TransportHeader().Push(20), bytes.Repeat([]byte{0x71}, 20))
	copy(pkt.NetworkHeader().Push(20), bytes.Repeat([]byte{0x42}, 20))
	return pkt
}
func TestOutboundPacketCopyPreservesHeaderOffsetAndSegments(t *testing.T) {
	pkt := outboundPacket()
	defer pkt.DecRef()
	old := pkt.ToView()
	want := append([]byte(nil), old.AsSlice()...)
	old.Release()
	for _, size := range []int{0, 1, 39, 40, 41, 701, len(want), len(want) + 16} {
		out := bytes.Repeat([]byte{0xee}, size+10)
		n := copyOutboundPacket(out[5:5+size], pkt)
		if n != min(size, len(want)) || !bytes.Equal(out[5:5+n], want[:n]) || !bytes.Equal(out[:5], bytes.Repeat([]byte{0xee}, 5)) || !bytes.Equal(out[5+size:], bytes.Repeat([]byte{0xee}, 5)) {
			t.Fatalf("copy size %d, copied %d", size, n)
		}
	}
}
func TestOutboundNotificationCloseUnblocksProducer(t *testing.T) {
	st, e := New("127.0.0.1:53")
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	pkt := outboundPacket()
	defer pkt.DecRef()
	var list stack.PacketBufferList
	list.PushBack(pkt)
	done := make(chan struct{})
	go func() { defer close(done); _, _ = st.ep.WritePackets(list) }()
	select {
	case <-done:
		t.Fatal("write completed without reader (lost synchronous backpressure)")
	case <-time.After(5 * time.Millisecond):
	}
	if e := st.Close(); e != nil {
		t.Fatal(e)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("producer stuck after close")
	}
	if st.ep.NumQueued() != 0 {
		t.Fatal("packet queue was not drained")
	}
	if n, e := st.Read([][]byte{make([]byte, 1500)}, make([]int, 1), 16); n != 0 || !errors.Is(e, os.ErrClosed) {
		t.Fatalf("read after close %d %v", n, e)
	}
}

func TestOutboundConcurrentReadWriteClose(t *testing.T) {
	st, e := New("127.0.0.1:53")
	if e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pkt := outboundPacket()
			defer pkt.DecRef()
			var list stack.PacketBufferList
			list.PushBack(pkt)
			for {
				select {
				case <-st.done:
					return
				default:
				}
				_, _ = st.ep.WritePackets(list)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := [][]byte{make([]byte, 1500)}
		sizes := make([]int, 1)
		for {
			if _, e := st.Read(buf, sizes, 16); e != nil {
				return
			}
		}
	}()
	time.Sleep(10 * time.Millisecond)
	if e := st.Close(); e != nil {
		t.Fatal(e)
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("read or writer stuck after close")
	}
}
