package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// See tunnel.proto for how clusters of different versions get along.

// featureRestrict: options.deny is obeyed.
const featureRestrict = "restrict"

// features are what this version tells others that it supports.
var features = []string{featureRestrict}

var (
	errUnsupported = errors.New("目标集群的版本不支持此操作，请升级")
	// ErrOutdated is about a service of a newer cluster.
	ErrOutdated = errors.New("本集群的版本不支持此服务，请升级")
)

// understood refuses a message with fields that only newer versions know.
func understood(m proto.Message) error {
	if len(m.ProtoReflect().GetUnknown()) > 0 {
		return errUnsupported
	}
	return nil
}

// Supported reports whether this version can let users use a service.
func Supported(svc *pb.Service) bool {
	_, known := pb.ServiceType_name[int32(svc.Type)]
	return known && svc.Type != pb.ServiceType_SERVICE_TYPE_UNSPECIFIED &&
		!slices.ContainsFunc(svc.Requires, func(f string) bool { return !slices.Contains(features, f) })
}

// Editable reports whether this version knows all settings of a service that a
// peer lets us edit.
func Editable(svc *pb.Service) bool {
	if len(svc.Settings) == 0 {
		return true // it doesn't let us
	}
	_, err := parseForm(svc.Settings)
	return err == nil
}

var errorCodes = map[pb.ErrorCode]error{
	pb.ErrorCode_ERROR_CODE_NOT_FOUND:   ErrNotFound,
	pb.ErrorCode_ERROR_CODE_EXISTS:      ErrExists,
	pb.ErrorCode_ERROR_CODE_STATIC:      ErrStatic,
	pb.ErrorCode_ERROR_CODE_NOT_ALLOWED: errNotAllowed,
	pb.ErrorCode_ERROR_CODE_UNSUPPORTED: errUnsupported,
}

func codeOf(err error) pb.ErrorCode {
	for code, e := range errorCodes {
		if errors.Is(err, e) {
			return code
		}
	}
	return pb.ErrorCode_ERROR_CODE_UNSPECIFIED
}

// errorOf is the error of a peer. The console can only translate texts of its
// own version, so those are preferred.
func errorOf(code pb.ErrorCode, text string) error {
	if err := errorCodes[code]; err != nil {
		return err
	}
	return errors.New(text)
}

// Actor is a user of the cluster where a request comes from.
type Actor struct{ User, Address string }

type actorKey struct{}

// WithActor sets for whom services are opened with the context.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, actorKey{}, a)
}

func ActorOf(ctx context.Context) Actor {
	a, _ := ctx.Value(actorKey{}).(Actor)
	return a
}

func (a Actor) proto() *pb.Actor { return &pb.Actor{User: a.User, Address: a.Address} }

// actorFrom is what a peer says, which is good for logs only.
func actorFrom(a *pb.Actor) Actor {
	return Actor{User: clip(a.GetUser()), Address: clip(a.GetAddress())}
}

// clip limits what others can put into our logs.
func clip(s string) string {
	const limit = 200
	if len(s) > limit {
		s = strings.ToValidUTF8(s[:limit], "") + "…"
	}
	return s
}
