package processors

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFreshQueueReserveAndBackfillCap(t *testing.T) {
	t.Parallel()

	reserveCases := []struct {
		queueCap int
		want     int
	}{
		{0, 0},
		{1, 0},
		{3, 0},
		{4, 1},
		{16, 4},
		{100, 25},
		{512, 128},
		{1000, 128},
		{10000, 128},
	}
	for _, tc := range reserveCases {
		require.Equal(t, tc.want, freshQueueReserve(tc.queueCap), "queueCap=%d", tc.queueCap)
	}

	// QueueCapacity=1000 => freshReserve=128, backfill ceiling=872.
	require.Equal(t, 32, backfillAdmissionCap(1000, 10000, 32, 0, 0))
	require.Equal(t, 32, backfillAdmissionCap(1000, 10000, 32, 800, 800))
	require.Equal(t, 12, backfillAdmissionCap(1000, 10000, 32, 860, 860))
	require.Equal(t, 0, backfillAdmissionCap(1000, 10000, 32, 872, 872))
	require.Equal(t, 0, backfillAdmissionCap(1000, 10000, 32, 950, 950))

	// RetainedJobs limit still applies.
	require.Equal(t, 5, backfillAdmissionCap(1000, 1000, 32, 0, 995))

	// Tiny queue (QueueCapacity=1 => freshReserve=0) still admits 1.
	require.Equal(t, 1, backfillAdmissionCap(1, 10, 32, 0, 0))
}

func TestProcessorConcurrencyBoundsAndTransportPool(t *testing.T) {
	t.Parallel()

	cfg := NewDefaultConfig()
	require.Equal(t, 2, cfg.Concurrency, "default concurrency must remain unchanged")
	require.NoError(t, cfg.Validate())

	cfg.Concurrency = 32
	require.NoError(t, cfg.Validate(), "concurrency up to 32 must be valid")

	cfg.Concurrency = 33
	require.Error(t, cfg.Validate(), "concurrency above 32 must be rejected")

	tr := NewTransport(5 * time.Second)
	httpTr, ok := tr.client.Transport.(*http.Transport)
	require.True(t, ok)
	require.Equal(t, 32, httpTr.MaxConnsPerHost)
	require.Equal(t, 32, httpTr.MaxIdleConns)
	require.Equal(t, 32, httpTr.MaxIdleConnsPerHost)
}

func TestProcessorControlWorkerReadsUseForKeyShare(t *testing.T) {
	t.Parallel()

	for _, file := range []string{"queue.go", "store.go"} {
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		src := string(raw)
		require.NotContains(t, src, "processor_control WHERE singleton FOR SHARE",
			"%s must use FOR KEY SHARE on processor_control reads so Scan's FOR NO KEY UPDATE never blocks workers", file)
		require.Contains(t, src, "processor_control WHERE singleton FOR KEY SHARE",
			"%s must lock processor_control with FOR KEY SHARE", file)
	}
}
