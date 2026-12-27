package webtransport

import (
	"context"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/stretchr/testify/require"
)

func TestIncomingStreamsMapAddStreamAfterCloseSession(t *testing.T) {
	ctx := context.Background()
	clientConn, serverConn := newConnPair(t, newUDPConnLocalhost(t), newUDPConnLocalhost(t))
	streams := newIncomingStreamsMap[*Stream](maxStreamsLimit, nil)
	uniStreams := newIncomingStreamsMap[*ReceiveStream](maxStreamsLimit, nil)

	serverStr, err := serverConn.OpenStream()
	require.NoError(t, err)
	_, err = serverStr.Write([]byte("x"))
	require.NoError(t, err)
	clientStr, err := clientConn.AcceptStream(ctx)
	require.NoError(t, err)
	streamID := clientStr.StreamID()
	require.NoError(t, streams.AddStream(streamID, newStream(clientStr, nil, nil, nil, nil, nil, func() { streams.RemoveStream(streamID) }, 0)))

	str, err := streams.AcceptStream(ctx)
	require.NoError(t, err)
	require.NotNil(t, str)

	sessionErr := &SessionError{ErrorCode: 42, Message: "bye"}
	streams.CloseSession(sessionErr)
	uniStreams.CloseSession(sessionErr)
	_, err = streams.AcceptStream(ctx)
	require.ErrorIs(t, err, sessionErr)

	serverStr, err = serverConn.OpenStream()
	require.NoError(t, err)
	_, err = serverStr.Write([]byte("x"))
	require.NoError(t, err)
	clientStr, err = clientConn.AcceptStream(ctx)
	require.NoError(t, err)
	streamID = clientStr.StreamID()
	require.NoError(t, streams.AddStream(streamID, newStream(clientStr, nil, nil, nil, nil, nil, func() { streams.RemoveStream(streamID) }, 0)))

	select {
	case <-serverStr.Context().Done():
		require.ErrorIs(t,
			context.Cause(serverStr.Context()),
			&quic.StreamError{Remote: true, StreamID: serverStr.StreamID(), ErrorCode: WTSessionGoneErrorCode},
		)
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}

	serverUniStr, err := serverConn.OpenUniStream()
	require.NoError(t, err)
	_, err = serverUniStr.Write([]byte("x"))
	require.NoError(t, err)
	clientUniStr, err := clientConn.AcceptUniStream(ctx)
	require.NoError(t, err)
	uniStreamID := clientUniStr.StreamID()
	require.NoError(t,
		uniStreams.AddStream(
			uniStreamID,
			newReceiveStream(clientUniStr, 0, func() { uniStreams.RemoveStream(uniStreamID) }, nil, nil),
		),
	)

	select {
	case <-serverUniStr.Context().Done():
		require.ErrorIs(t,
			context.Cause(serverUniStr.Context()),
			&quic.StreamError{Remote: true, StreamID: serverUniStr.StreamID(), ErrorCode: WTSessionGoneErrorCode},
		)
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestIncomingStreamsMapCloseSessionUnblocksAcceptStream(t *testing.T) {
	streams := newIncomingStreamsMap[*Stream](maxStreamsLimit, nil)
	sessionErr := &SessionError{ErrorCode: 42, Message: "bye"}

	errChan := make(chan error, 1)
	go func() {
		_, err := streams.AcceptStream(t.Context())
		errChan <- err
	}()

	streams.CloseSession(sessionErr)
	select {
	case err := <-errChan:
		require.ErrorIs(t, err, sessionErr)
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestIncomingStreamsMapQueuesMaxStreamsOnRemove(t *testing.T) {
	var capsules []uint64
	streams := newIncomingStreamsMap[*ReceiveStream](3, func(limit uint64) {
		capsules = append(capsules, limit)
	})

	require.NoError(t, streams.AddStream(1, newReceiveStream(nil, 0, nil, nil, nil)))
	require.NoError(t, streams.AddStream(2, newReceiveStream(nil, 0, nil, nil, nil)))

	streams.RemoveStream(1)
	require.Equal(t, []uint64{4}, capsules)

	streams.RemoveStream(2)
	require.Equal(t, []uint64{4, 5}, capsules)
}

func TestIncomingStreamsMapMaxStreamsLimit(t *testing.T) {
	var capsules []uint64
	streams := newIncomingStreamsMap[*ReceiveStream](maxStreamsLimit-1, func(limit uint64) {
		capsules = append(capsules, limit)
	})

	require.NoError(t, streams.AddStream(1, newReceiveStream(nil, 0, nil, nil, nil)))
	require.NoError(t, streams.AddStream(2, newReceiveStream(nil, 0, nil, nil, nil)))

	streams.RemoveStream(1)
	require.Equal(t, []uint64{maxStreamsLimit}, capsules)

	streams.RemoveStream(2)
	require.Equal(t, []uint64{maxStreamsLimit}, capsules)
}

func TestIncomingStreamsMapRejectsStreamOverLimit(t *testing.T) {
	streams := newIncomingStreamsMap[*ReceiveStream](1, nil)
	require.NoError(t, streams.AddStream(1, newReceiveStream(nil, 0, nil, nil, nil)))
	err := streams.AddStream(2, newReceiveStream(nil, 0, nil, nil, nil))
	require.ErrorIs(t, err, &http3.Error{ErrorCode: http3.ErrCode(WTFlowControlErrorCode)})
	require.ErrorContains(t, err, "peer opened more than 1 streams")
}

func TestAcceptQueueMultipleConsumers(t *testing.T) {
	q := newAcceptQueue[int]()
	for i := range 3 {
		q.add(i)
	}
	// every item needs to wake up a consumer, even if all consumers found the queue empty before
	for range 3 {
		require.Len(t, q.c, 1)
		<-q.c
		_, ok := q.next()
		require.True(t, ok)
	}
}
