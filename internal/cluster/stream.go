package cluster

import (
	"net"

	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

const chunkSize = 32 << 10

// chunkStream is satisfied by both the client and server side of Tunnel.Data.
type chunkStream interface {
	Send(*pb.Chunk) error
	Recv() (*pb.Chunk, error)
}

// sendAll copies conn to the stream until either fails. gRPC's per-stream flow
// control makes Send block, so a slow reader pushes back on the source.
func sendAll(s chunkStream, conn net.Conn) {
	for {
		// gRPC may hold on to the message after Send returns, so each chunk
		// needs its own buffer.
		buf := make([]byte, chunkSize)
		n, err := conn.Read(buf)
		if n > 0 && s.Send(&pb.Chunk{Data: buf[:n]}) != nil {
			return
		}
		if err != nil {
			return
		}
	}
}

// recvAll copies the stream to conn until either fails, then closes conn.
func recvAll(s chunkStream, conn net.Conn) {
	defer conn.Close()
	for {
		c, err := s.Recv()
		if err != nil {
			return
		}
		if _, err := conn.Write(c.Data); err != nil {
			return
		}
	}
}

// bridgeServer runs in a Data handler. Returning ends the stream, which gRPC
// does only after flushing everything that was sent.
func bridgeServer(s pb.Tunnel_DataServer, conn net.Conn) {
	go recvAll(s, conn)
	sendAll(s, conn)
	conn.Close()
}

// bridgeClient is the dialing side's counterpart. The caller must cancel the
// stream's context only after it returns: cancelling earlier would drop chunks
// that are still queued.
func bridgeClient(s pb.Tunnel_DataClient, conn net.Conn) {
	go func() {
		sendAll(s, conn)
		_ = s.CloseSend()
	}()
	recvAll(s, conn)
}
