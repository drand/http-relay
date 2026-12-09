package grpc

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	proto "github.com/drand/drand/v2/protobuf/drand"
	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/credentials/insecure"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/protoadapt"
)

var clock func() time.Time

// FallbackTimeout is the first penalty of a node that fails a call, see the fallback balancer.
var FallbackTimeout = 3 * time.Second

// defaultTimeout bounds an attempt of a unary call that the node answers without waiting for a beacon.
const defaultTimeout = 5 * time.Second

func init() {
	balancer.Register(NewFallbackBuilder(FallbackTimeout))
	// registers the logging_pick_first_with_fallback balancer
	balancer.Register(NewLoggingBalancerBuilder("pick_first_with_fallback", slog.With("service", "balancer")))
	if err := bindMetrics(); err != nil {
		slog.Error("Failed to bind metrics during grpc init", "err", err)
	}
	clock = time.Now
}

type logger interface {
	Error(msg string, args ...any)
	Warn(msg string, args ...any)
	Info(msg string, args ...any)
	Debug(msg string, args ...any)
}

// Client represent a drand GRPC client, it connects to the nodes at serverAddr, stores the connection in conn
// it has a knownChains map of known chain info keyed using the hex-encoded chainhash of a beacon chain.
type Client struct {
	conn        *grpc.ClientConn
	pc          proto.PublicClient
	serverAddr  string
	knownChains sync.Map
	// timeout bounds each attempt of a unary call, see retry.
	timeout time.Duration
	log     logger

	// ctx bounds the shared streams used by Next, Close cancels it.
	ctx    context.Context
	cancel context.CancelFunc
	nextMu sync.Mutex
	// streams is keyed by hex-encoded chain hash
	streams                map[string]*sharedStream
	minBackoff, maxBackoff time.Duration
	// nodes is how many nodes serve the connection, the Next stream tries each of them before failing its callers.
	nodes int
}

func newClient(pc proto.PublicClient, l logger) *Client {
	ctx, cancel := context.WithCancel(context.Background())
	return &Client{
		pc:         pc,
		timeout:    defaultTimeout,
		log:        l,
		ctx:        ctx,
		cancel:     cancel,
		streams:    make(map[string]*sharedStream),
		minBackoff: defaultMinBackoff,
		maxBackoff: defaultMaxBackoff,
		nodes:      1,
	}
}

// NewClient establishes a new non-TLS grpc connection to the provided server address. It takes a logger.
func NewClient(serverAddr string, l logger) (*Client, error) {
	l.Debug("NewClient", "serverAddr", serverAddr)

	// setup metrics for GRPC calls
	clMetrics := grpcprom.NewClientMetrics(
		grpcprom.WithClientHandlingTimeHistogram(
			// Based on our current AWS same region latency:
			//  P50       P75      P90       P95      P99      P99.9     P99.99
			//  1.094ms  6.62ms  17.886ms  25.78ms  48.124ms  81.533ms  123.466ms
			// with extra long buckets to try and catch the connections that are "too early"
			grpcprom.WithHistogramBuckets([]float64{.002, .007, .02, .05, .125, .5, 1, 2, 5, 10, 25}),
		),
	)

	if err := ClientMetrics.Register(clMetrics); err != nil {
		l.Error("failed to register grpc client metrics", "err", err)
	}

	client := newClient(nil, l)
	conn, err := grpc.NewClient(serverAddr,
		grpc.WithDefaultServiceConfig(`{"loadBalancingPolicy":"logging_pick_first_with_fallback"}`),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(
			// first, so that the metrics and logs see each attempt
			client.retry,
			clMetrics.UnaryClientInterceptor(),
			UsedEndpointInterceptor(l),
		),
		grpc.WithChainStreamInterceptor(
			clMetrics.StreamClientInterceptor(),
		),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
	)
	if err != nil {
		l.Error("Unable to dial new grpc client", "err", err)
	}
	client.pc = proto.NewPublicClient(conn)
	client.conn = conn
	client.serverAddr = serverAddr
	// the fallback resolver splits its target on commas
	client.nodes = strings.Count(serverAddr, ",") + 1

	// we do a GetChains call to pre-populate the knownChains
	_, err = client.GetChains(context.Background())
	return client, err
}

// SetTimeout sets how long an attempt of a unary call may take before the node is penalized and the call retried on
// another one. Calls that the node holds until a beacon arrives get one chain period and a second more. It is not safe
// to call concurrently with calls, and does not apply to the GetChains call of NewClient.
func (c *Client) SetTimeout(timeout time.Duration) {
	c.log.Debug("Client SetTimeout")

	c.timeout = timeout
}

type callerKey struct{}

// attemptTimeout replaces Client.timeout for one call.
type attemptTimeout struct {
	grpc.EmptyCallOption
	d time.Duration
}

// attemptContext returns the context of an attempt that ends after d, keeping ctx for nodeFault to tell the caller's
// deadline from the attempt's.
func attemptContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithValue(ctx, callerKey{}, ctx), d)
}

// retry is a unary interceptor bounding each attempt by c.timeout, that retries a failed call once on another node
// unless the caller gave up. The balancer only moves on by itself after transport failures, while a node lagging
// behind, or missing a chain, returns plain errors.
func (c *Client) retry(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	d := c.timeout
	for _, o := range opts {
		if t, ok := o.(attemptTimeout); ok {
			d = t.d
		}
	}
	attempt := func(ctx context.Context) error {
		ctx, cancel := attemptContext(ctx, d)
		defer cancel()
		return invoker(ctx, method, req, reply, cc, opts...)
	}

	ctx, served := TrackNode(ctx)
	err := attempt(ctx)
	if err == nil || ctx.Err() != nil {
		return err
	}
	c.log.Debug("retrying on another node", "method", method, "node", served(), "err", err)
	return attempt(AvoidNodes(ctx, served()))
}

func (c *Client) Close() error {
	c.log.Debug("Client Closing")

	c.cancel()
	return c.conn.Close()
}

// GetBeacon will fetch the requested beacon. Beacons starts at 1, asking for 0 provides the latest, asking for
// the next one will most likely cause the server to wait until it's produced to send it your way.
func (c *Client) GetBeacon(ctx context.Context, m *proto.Metadata, round uint64) (*HexBeacon, error) {
	c.log.Debug("Client GetBeacon", "round", round)

	in := &proto.PublicRandRequest{
		Round:    round,
		Metadata: m,
	}

	var opts []grpc.CallOption
	if round > 0 {
		info, err := c.GetChainInfo(ctx, m)
		if err != nil {
			return nil, err
		}
		// A node holds a request for the round after its latest one until that round arrives, for at most one
		// period and a second: the relay asks for it whenever its clock is ahead of the chain. So a hung node is only
		// detected that late on round requests.
		wait := time.Duration(info.Period)*time.Second + time.Second
		opts = append(opts, attemptTimeout{d: wait + c.timeout})
	}
	randResp, err := c.pc.PublicRand(ctx, in, opts...)
	if err != nil {
		return nil, err
	}

	return NewHexBeacon(randResp), nil
}

// Watch returns new randomness as it becomes available. Each call opens its own stream and the node only keeps the
// latest stream per peer address, so concurrent calls for the same chain break each other: prefer Next.
func (c *Client) Watch(ctx context.Context, m *proto.Metadata) <-chan *HexBeacon {
	c.log.Debug("Client Watch")
	stream, err := c.pc.PublicRandStream(ctx, &proto.PublicRandRequest{Round: 0, Metadata: m})
	ch := make(chan *HexBeacon, 1)
	if err != nil {
		close(ch)
		return ch
	}
	go func() {
		defer close(ch)
		for {
			next, err := stream.Recv()
			switch {
			case err != nil:
				c.log.Error("public rand stream error", "err", err)
				return
			case stream.Context().Err() != nil:
				c.log.Error("public rand stream Ctx error", "err", stream.Context().Err())
				return
			case ctx.Err() != nil:
				c.log.Error("watch outer Ctx error", "err", stream.Context().Err())
				return
			}
			ch <- NewHexBeacon(next)
		}
	}()
	return ch
}

// Check is relying on GRPC default health reporting service, it does not indicate whether a node is behind or not,
// only whether a node is currently up or not.
func (c *Client) Check(ctx context.Context) error {
	c.log.Debug("Client Check")

	resp, err := healthgrpc.NewHealthClient(c.conn).Check(ctx, &healthgrpc.HealthCheckRequest{})
	if err != nil {
		return err
	}

	if resp.GetStatus() != healthgrpc.HealthCheckResponse_SERVING {
		return fmt.Errorf("grpc health: not serving")
	}

	return nil
}

// JsonInfoV1 is the V1 representation of the chain info.
type JsonInfoV1 struct {
	PublicKey   HexBytes        `json:"public_key"`
	Period      uint32          `json:"period"`
	GenesisTime int64           `json:"genesis_time"`
	Hash        HexBytes        `json:"hash"`
	GroupHash   HexBytes        `json:"groupHash"`
	SchemeID    string          `json:"schemeID,omitempty"`
	Metadata    *proto.Metadata `json:"metadata,omitempty"`
}

// JsonInfoV2 is the V2 representation of the chain info, which contains breaking changes compared to V1.
type JsonInfoV2 struct {
	PublicKey   HexBytes `json:"public_key"`
	Period      uint32   `json:"period"`
	GenesisTime int64    `json:"genesis_time"`
	GenesisSeed HexBytes `json:"genesis_seed,omitempty"`
	Hash        HexBytes `json:"chain_hash"`
	Scheme      string   `json:"scheme"`
	BeaconId    string   `json:"beacon_id"`
	// GroupSize is the number of nodes in the current group, it changes upon resharing.
	GroupSize uint32 `json:"group_size,omitempty"`

	fetched time.Time
}

func NewInfoV2(resp *proto.ChainInfoPacket) *JsonInfoV2 {
	return &JsonInfoV2{
		PublicKey:   resp.GetPublicKey(),
		BeaconId:    resp.GetMetadata().GetBeaconID(),
		Period:      resp.GetPeriod(),
		Scheme:      resp.GetSchemeID(),
		GenesisTime: resp.GetGenesisTime(),
		GenesisSeed: resp.GetGroupHash(),
		Hash:        resp.GetMetadata().GetChainHash(),
		GroupSize:   resp.GetGroupSize(),
		fetched:     clock(),
	}
}

func (info *JsonInfoV2) ExpectedNext() (expectedTime int64, expectedRound uint64) {
	p := int64(info.Period)
	// we rely on integer division rounding down, plus one because round 1 happened at GenesisTime
	current := ((clock().Unix() - info.GenesisTime) / p) + 1
	// current + 1 is the next round, but the off by one gives us the correct time
	return current*p + info.GenesisTime, uint64(current) + 1
}

// SecondsUntilRound returns the number of seconds from now until the given round becomes available.
// Round N happens at GenesisTime + (N-1)*Period. Used for cache duration when returning "future beacon" errors.
func (info *JsonInfoV2) SecondsUntilRound(round uint64) int64 {
	if round == 0 {
		return 0
	}
	p := int64(info.Period)
	roundTime := info.GenesisTime + int64(round-1)*p
	secs := roundTime - clock().Unix()
	if secs < 0 {
		return 0
	}
	return secs
}

func (j *JsonInfoV2) V1() *JsonInfoV1 {
	return &JsonInfoV1{
		PublicKey:   j.PublicKey,
		Period:      j.Period,
		GenesisTime: j.GenesisTime,
		Hash:        j.Hash,
		GroupHash:   j.GenesisSeed,
		SchemeID:    j.Scheme,
		Metadata:    &proto.Metadata{BeaconID: j.BeaconId},
	}
}

func (j *JsonInfoV1) V2() *JsonInfoV2 {
	return &JsonInfoV2{
		PublicKey:   j.PublicKey,
		Period:      j.Period,
		GenesisTime: j.GenesisTime,
		Hash:        j.Hash,
		GenesisSeed: j.GroupHash,
		BeaconId:    j.Metadata.GetBeaconID(),
		Scheme:      j.SchemeID,
	}
}

// GetChainInfo returns the chain info for the requested chainhash or beacon ID in the provided Metadata, the Metadata
// should specify either a beacon ID or a chain hash, not both in order to benefit from in chain info caching.
func (c *Client) GetChainInfo(ctx context.Context, m *proto.Metadata) (*JsonInfoV2, error) {
	c.log.Debug("Client GetChainInfo")

	// typically either chain hash or beacon id are set, not both, unless the API is misused
	if info, ok := c.knownChains.Load(hex.EncodeToString(m.GetChainHash()) + m.GetBeaconID()); ok {
		res, ok := info.(*JsonInfoV2)
		if ok {
			return res, nil
		}
		c.log.Error("Client GetChainInfo: unexpected non-JsonInfoV2 content in map", "res", res)
	}

	c.log.Debug("Client GetChainInfo knownChains", "cache", "MISS")

	return c.fetchChainInfo(ctx, m)
}

// groupSizeTTL bounds how long FreshChainInfo serves a cached group size.
const groupSizeTTL = time.Minute

// FreshChainInfo is GetChainInfo with a group size at most groupSizeTTL old. If the refresh fails, it returns the
// cached chain info, whose other fields never change for a given chain.
func (c *Client) FreshChainInfo(ctx context.Context, m *proto.Metadata) (*JsonInfoV2, error) {
	cached, err := c.GetChainInfo(ctx, m)
	if err != nil || clock().Sub(cached.fetched) < groupSizeTTL {
		return cached, err
	}

	info, err := c.fetchChainInfo(ctx, m)
	if err != nil {
		c.log.Warn("Client FreshChainInfo: serving a stale group size", "err", err)
		return cached, nil
	}
	return info, nil
}

func (c *Client) fetchChainInfo(ctx context.Context, m *proto.Metadata) (*JsonInfoV2, error) {
	resp, err := c.pc.ChainInfo(ctx, &proto.ChainInfoRequest{Metadata: m})
	if err != nil {
		return nil, err
	}

	info := NewInfoV2(resp)
	c.knownChains.Store(info.Hash.String(), info)

	// we also have a shortcut for handling beacon IDs, which relies on the fact that we expect either chain hash
	// or beacon ID in metadata, not both.
	c.knownChains.Store(info.BeaconId, info)

	return info, nil
}

// GetBeaconIds returns an array
func (c *Client) GetBeaconIds(ctx context.Context) ([]string, []*proto.Metadata, error) {
	c.log.Debug("Client GetBeaconIds")

	resp, err := c.pc.ListBeaconIDs(ctx, &proto.ListBeaconIDsRequest{})
	if err != nil {
		c.log.Error("client.GetBeaconIds", "err", err)
		return nil, nil, err
	}

	beaconIds := resp.GetIds()
	metadatas := resp.GetMetadatas()

	if len(beaconIds) != len(metadatas) {
		return nil, nil, fmt.Errorf("invalid response: received %d beacon IDs (%v) but %d metadata packets", len(beaconIds), beaconIds, len(metadatas))
	}

	return beaconIds, metadatas, nil
}

// GetChains returns an array of chain-hashes available on that grpc node. It does 1 ListBeaconIDs call and n calls to
// get the ChainInfo, so it's a relatively noisy path. It uses an internal sync.Map in the Client to keep a cache of
// valid chain info data, since the chain infos are stable and do not change over time.
func (c *Client) GetChains(ctx context.Context) ([]string, error) {
	c.log.Debug("Client GetChains")

	beaconIds, metadatas, err := c.GetBeaconIds(ctx)
	if err != nil {
		c.log.Error("client.ListBeaconIDs error when getting beacon IDs", "err", err)
		return nil, err
	}

	chains := make([]string, 0, len(metadatas))
	for i, meta := range metadatas {
		chain := meta.GetChainHash()
		strChain := hex.EncodeToString(chain)
		chains = append(chains, strChain)
		_, ok := c.knownChains.Load(strChain)
		if ok {
			continue
		}

		in := &proto.ChainInfoRequest{
			Metadata: &proto.Metadata{ChainHash: chain},
		}

		info, err := c.pc.ChainInfo(ctx, in)
		if err != nil {
			c.log.Error("invalid call to ChainInfo", "err", err)
			return nil, err
		}

		hash := info.GetHash()
		if !bytes.Equal(chain, hash) {
			return nil, fmt.Errorf("invalid chainhash %q for chain %q", hash, chain)
		}
		c.knownChains.Store(strChain, NewInfoV2(info))

		if id := info.GetMetadata().GetBeaconID(); id != "" {
			if beaconIds[i] != id {
				c.log.Warn("potential mismatch of beacon ID and chain hash", "metadata", info.GetMetadata(), "index", i, "beaconIds", beaconIds, "chain", strChain)
			}
			c.knownChains.Store(id, NewInfoV2(info))
		}
	}

	return chains, err
}

func (c *Client) String() string {
	return c.serverAddr
}

const jsonIndent = "  "

// ToJSON marshals the input into a json string.
//
// If marshal fails, it falls back to fmt.Sprintf("%+v").
func ToJSON(e any) string {
	if ee, ok := e.(protoadapt.MessageV1); ok {
		e = protoadapt.MessageV2Of(ee)
	}

	if ee, ok := e.(protoadapt.MessageV2); ok {
		mm := protojson.MarshalOptions{
			Indent:    jsonIndent,
			Multiline: true,
		}
		ret, err := mm.Marshal(ee)
		if err != nil {
			// This may fail for proto.Anys, e.g. for xDS v2, LDS, the v2
			// messages are not imported, and this will fail because the message
			// is not found.
			return fmt.Sprintf("%+v", ee)
		}
		return string(ret)
	}

	ret, err := json.MarshalIndent(e, "", jsonIndent)
	if err != nil {
		return fmt.Sprintf("%+v", e)
	}
	return string(ret)
}

// FormatJSON formats the input json bytes with indentation.
//
// If Indent fails, it returns the unchanged input as string.
func FormatJSON(b []byte) string {
	var out bytes.Buffer
	err := json.Indent(&out, b, "", jsonIndent)
	if err != nil {
		return string(b)
	}
	return out.String()
}
