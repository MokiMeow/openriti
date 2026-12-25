// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package clusteragent

import (
	"bytes"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStdinPipeReader_DeliversQueuedDataBeforeEOF(t *testing.T) {
	// More writes than any fixed-size queue should be trusted to hold in order.
	for _, writes := range []int{0, 1, 2, 500} {
		t.Run(fmt.Sprintf("%d writes", writes), func(t *testing.T) {
			r := newStdinPipeReader()
			var want bytes.Buffer
			for i := range writes {
				chunk := fmt.Appendf(nil, "line %d\n", i)
				want.Write(chunk)
				r.Write(chunk)
			}
			r.Close()

			got, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Equal(t, want.String(), string(got))
		})
	}
}

func TestStdinPipeReader_SplitsAChunkLargerThanTheReadBuffer(t *testing.T) {
	r := newStdinPipeReader()
	r.Write([]byte("abcde"))
	r.Close()

	p := make([]byte, 2)
	for _, want := range []string{"ab", "cd", "e"} {
		n, err := r.Read(p)
		require.NoError(t, err)
		assert.Equal(t, want, string(p[:n]))
	}
	_, err := r.Read(p)
	assert.ErrorIs(t, err, io.EOF)
}

func TestStdinPipeReader_BlockedReadWakesUp(t *testing.T) {
	type result struct {
		data string
		err  error
	}
	read := func(r *stdinPipeReader) <-chan result {
		done := make(chan result, 1)
		go func() {
			p := make([]byte, 16)
			n, err := r.Read(p)
			done <- result{string(p[:n]), err}
		}()
		return done
	}
	wait := func(done <-chan result) result {
		select {
		case res := <-done:
			return res
		case <-time.After(5 * time.Second):
			t.Fatal("Read did not return")
			return result{}
		}
	}

	r := newStdinPipeReader()
	done := read(r)
	r.Write([]byte("hi"))
	assert.Equal(t, result{data: "hi"}, wait(done))

	done = read(r)
	r.Close()
	assert.Equal(t, result{err: io.EOF}, wait(done))

	r.Write([]byte("late"))
	r.Close()
	assert.Equal(t, result{err: io.EOF}, wait(read(r)))
}
