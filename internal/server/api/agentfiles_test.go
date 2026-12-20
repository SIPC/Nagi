package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"testing"
	"testing/iotest"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type uploadNode struct {
	nagiv1.UnimplementedMeshServiceServer
	commits chan []byte
}

func (s *uploadNode) VolumeUpload(stream nagiv1.MeshService_VolumeUploadServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if !first.GetCreateOnly() || first.GetRef().GetPath() != "a.bin" {
		return errors.New("missing upload precondition")
	}
	h := sha256.New()
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			s.commits <- h.Sum(nil)
			return stream.SendAndClose(&nagiv1.VolumeUploadResponse{})
		}
		if err != nil {
			return err
		}
		h.Write(chunk.GetData())
	}
}

func TestSendVolumeFile(t *testing.T) {
	ln := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	node := &uploadNode{commits: make(chan []byte, 2)}
	nagiv1.RegisterMeshServiceServer(srv, node)
	go srv.Serve(ln)
	defer srv.Stop()
	cc, err := grpc.NewClient("passthrough:///node", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	send := func(r io.Reader) error {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stream, err := nagiv1.NewMeshServiceClient(cc).VolumeUpload(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return sendVolumeFile(stream, &nagiv1.VolumeUploadChunk{Ref: &nagiv1.VolumeFileRef{Path: "a.bin"}, CreateOnly: true}, r)
	}
	data := make([]byte, 100<<20)
	data[0], data[len(data)-1] = 1, 2
	if err := send(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(data)
	if !bytes.Equal(<-node.commits, want[:]) {
		t.Fatal("mesh content mismatch")
	}
	broken := io.MultiReader(bytes.NewReader(data[:300000]), iotest.ErrReader(io.ErrUnexpectedEOF))
	if err := send(broken); err != io.ErrUnexpectedEOF || len(node.commits) != 0 {
		t.Fatalf("incomplete upload committed: %v", err)
	}
}
