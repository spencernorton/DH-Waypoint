package processors

import (
	"testing"
	"time"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	v2 "github.com/spencernorton/DH-Waypoint/processorapi/v2"
	"github.com/stretchr/testify/require"
)

func TestBatchDiscoveryFencesOtherIdentities(t *testing.T) {
	for _, failure := range []error{errNotFound, errRateLimited} {
		t.Run(failure.Error(), func(t *testing.T) {
			tr := NewTransport(time.Second)
			c := newCoalescer()
			k := coalesceKey{transport: tr, endpoint: "http://example.invalid"}
			j := v1.Job{}
			j.Contract = v2.Contract
			j.Processor.ID = "one"
			q := c.queue(k, j)
			j.Processor.ID = "two"
			other := c.queue(k, j)
			q.batches = 1
			q.probing = true
			other.probing = true
			other.limit = 1
			held := &coalesceItem{}
			other.waiting = []*coalesceItem{held}
			require.Equal(t, []*coalesceItem{held}, c.record(q, 1, time.Millisecond, true, failure))
			require.Empty(t, other.waiting)
			require.False(t, other.probing)
			require.Zero(t, other.batches)
			require.Equal(t, failure == errNotFound, tr.sendsAlone(k.endpoint, v2.Contract))
			require.False(t, tr.sendsAlone(k.endpoint, v1.Contract))
			tr.noBatch(k.endpoint, v1.Contract)
			tr.ClearStrictEndpoint(k.endpoint)
			require.False(t, tr.sendsAlone(k.endpoint, v2.Contract))
			require.False(t, tr.sendsAlone(k.endpoint, v1.Contract))
		})
	}
}
