package builder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"text/template"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/theQRL/qrysm/api"
	"github.com/theQRL/qrysm/api/client"
	"github.com/theQRL/qrysm/beacon-chain/rpc/qrl/shared"
	field_params "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/consensus-types/blocks"
	"github.com/theQRL/qrysm/consensus-types/interfaces"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	"github.com/theQRL/qrysm/monitoring/tracing"
	"github.com/theQRL/qrysm/network"
	"github.com/theQRL/qrysm/network/authorization"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/runtime/version"
	"go.opencensus.io/trace"
)

const (
	getExecHeaderPath          = "/qrl/v1/builder/header/{{.Slot}}/{{.ParentHash}}/{{.Pubkey}}"
	getStatus                  = "/qrl/v1/builder/status"
	postBlindedBeaconBlockPath = "/qrl/v1/builder/blinded_blocks"
	postRegisterValidatorPath  = "/qrl/v1/builder/validators"

	// Full execution payloads hex-encode transaction bytes in JSON. With
	// ML-DSA-87 signatures, even 600 simple transfers (12.6M gas, below the
	// 20M execution gas cap) exceed the default 8 MiB response limit. Allow
	// 32 MiB for this endpoint, covering twice the 10 MiB gossip payload
	// limit plus JSON overhead, without enlarging other response limits.
	maxExecutionPayloadResponseSize int64 = 32 << 20
)

var errMalformedHostname = errors.New("hostname must include port, separated by one colon, like example.com:3500")
var errMalformedRequest = errors.New("required request data are missing")
var errNotBlinded = errors.New("submitted block is not blinded")

// ClientOpt is a functional option for the Client type (http.Client wrapper)
type ClientOpt func(*Client)

type observer interface {
	observe(r *http.Request) error
}

func WithObserver(m observer) ClientOpt {
	return func(c *Client) {
		c.obvs = append(c.obvs, m)
	}
}

type requestLogger struct{}

func (*requestLogger) observe(r *http.Request) (e error) {
	b := bytes.NewBuffer(nil)
	if r.Body == nil {
		log.WithFields(log.Fields{
			"body-base64": "(nil value)",
			"url":         r.URL.String(),
		}).Info("Builder http request")
		return nil
	}
	t := io.TeeReader(r.Body, b)
	defer func() {
		if r.Body != nil {
			e = r.Body.Close()
		}
	}()
	body, err := io.ReadAll(t)
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(b)
	log.WithFields(log.Fields{
		"body-base64": string(body),
		"url":         r.URL.String(),
	}).Info("Builder http request")

	return nil
}

var _ observer = &requestLogger{}

// BuilderClient provides a collection of helper methods for calling Builder API endpoints.
type BuilderClient interface {
	NodeURL() string
	GetHeader(ctx context.Context, slot primitives.Slot, parentHash [field_params.ExecutionBlockHashLength]byte, pubkey [field_params.MLDSA87PubkeyLength]byte) (SignedBid, error)
	RegisterValidator(ctx context.Context, svr []*qrysmpb.SignedValidatorRegistrationV1) error
	SubmitBlindedBlock(ctx context.Context, sb interfaces.ReadOnlySignedBeaconBlock) (interfaces.ExecutionData, error)
	Status(ctx context.Context) error
}

// Client provides a collection of helper methods for calling Builder API endpoints.
type Client struct {
	hc      *http.Client
	baseURL *url.URL
	obvs    []observer
}

// NewClient constructs a new client with the provided options (ex WithTimeout).
// `host` is the base host + port used to construct request urls. This value can be
// a URL string, or NewClient will assume an http endpoint if just `host:port` is used.
func NewClient(host string, opts ...ClientOpt) (*Client, error) {
	endpoint := covertEndPoint(host)
	u, err := urlForHost(endpoint.Url)
	if err != nil {
		return nil, err
	}
	c := &Client{
		hc:      &http.Client{},
		baseURL: u,
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

func urlForHost(h string) (*url.URL, error) {
	// try to parse as url (being permissive)
	u, err := url.Parse(h)
	if err == nil && u.Host != "" {
		return u, nil
	}
	// try to parse as host:port
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		return nil, errMalformedHostname
	}
	return &url.URL{Host: net.JoinHostPort(host, port), Scheme: "http"}, nil
}

// NodeURL returns a human-readable string representation of the beacon node base url.
func (c *Client) NodeURL() string {
	return c.baseURL.String()
}

type reqOption func(*http.Request)

// do is a generic, opinionated request function to reduce boilerplate amongst the methods in this package api/client/builder/types.go.
func (c *Client) do(ctx context.Context, method string, path string, body io.Reader, opts ...reqOption) (res []byte, err error) {
	return c.doWithMaxBodySize(ctx, method, path, body, client.MaxBodySize, opts...)
}

// doWithMaxBodySize overrides the successful-response limit for endpoints that
// return full payloads. Non-200 responses retain the smaller error-body limit.
func (c *Client) doWithMaxBodySize(ctx context.Context, method string, path string, body io.Reader, maxBodySize int64, opts ...reqOption) (res []byte, err error) {
	ctx, span := trace.StartSpan(ctx, "builder.client.do")
	defer func() {
		tracing.AnnotateError(span, err)
		span.End()
	}()

	u := c.baseURL.ResolveReference(&url.URL{Path: path})

	span.AddAttributes(trace.StringAttribute("url", u.String()),
		trace.StringAttribute("method", method))

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", api.JsonMediaType)
	}
	req.Header.Set("Accept", api.JsonMediaType)
	req.Header.Add("User-Agent", version.BuildData())
	for _, o := range opts {
		o(req)
	}
	for _, o := range c.obvs {
		if err = o.observe(req); err != nil {
			return
		}
	}
	r, err := c.hc.Do(req)
	if err != nil {
		return
	}
	defer func() {
		closeErr := r.Body.Close()
		if closeErr != nil {
			log.WithError(closeErr).Error("Failed to close response body")
		}
	}()
	if r.StatusCode != http.StatusOK {
		err = non200Err(r)
		return
	}
	if r.ContentLength > maxBodySize {
		return nil, errors.Errorf("builder response body exceeds size limit of %d bytes", maxBodySize)
	}
	// Read one extra byte to distinguish a response exactly at the limit from
	// a truncated one, including chunked responses without Content-Length.
	res, err = io.ReadAll(io.LimitReader(r.Body, maxBodySize+1))
	if err != nil {
		err = errors.Wrap(err, "error reading http response body from builder server")
		return
	}
	if int64(len(res)) > maxBodySize {
		return nil, errors.Errorf("builder response body exceeds size limit of %d bytes", maxBodySize)
	}
	return
}

var execHeaderTemplate = template.Must(template.New("").Parse(getExecHeaderPath))

func execHeaderPath(slot primitives.Slot, parentHash [field_params.ExecutionBlockHashLength]byte, pubkey [field_params.MLDSA87PubkeyLength]byte) (string, error) {
	v := struct {
		Slot       primitives.Slot
		ParentHash string
		Pubkey     string
	}{
		Slot:       slot,
		ParentHash: fmt.Sprintf("%#x", parentHash),
		Pubkey:     fmt.Sprintf("%#x", pubkey),
	}
	b := bytes.NewBuffer(nil)
	err := execHeaderTemplate.Execute(b, v)
	if err != nil {
		return "", errors.Wrapf(err, "error rendering exec header template with slot=%d, parentHash=%#x, pubkey=%#x", slot, parentHash, pubkey)
	}
	return b.String(), nil
}

// GetHeader is used by a proposing validator to request an execution payload header from the Builder node.
func (c *Client) GetHeader(ctx context.Context, slot primitives.Slot, parentHash [field_params.ExecutionBlockHashLength]byte, pubkey [field_params.MLDSA87PubkeyLength]byte) (SignedBid, error) {
	path, err := execHeaderPath(slot, parentHash, pubkey)
	if err != nil {
		return nil, err
	}
	hb, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	v := &VersionResponse{}
	if err := json.Unmarshal(hb, v); err != nil {
		return nil, errors.Wrapf(err, "error unmarshaling the builder GetHeader response, using slot=%d, parentHash=%#x, pubkey=%#x", slot, parentHash, pubkey)
	}
	switch strings.ToLower(v.Version) {
	case strings.ToLower(version.String(version.Zond)):
		hr := &ExecHeaderResponseZond{}
		if err := json.Unmarshal(hb, hr); err != nil {
			return nil, errors.Wrapf(err, "error unmarshaling the builder GetHeader response, using slot=%d, parentHash=%#x, pubkey=%#x", slot, parentHash, pubkey)
		}
		p, err := hr.ToProto()
		if err != nil {
			return nil, errors.Wrapf(err, "could not extract proto message from header")
		}
		return WrappedSignedBuilderBidZond(p)
	default:
		return nil, fmt.Errorf("unsupported header version %s", strings.ToLower(v.Version))
	}
}

// RegisterValidator encodes the SignedValidatorRegistrationV1 message to json (including hex-encoding the byte
// fields with 0x prefixes) and posts to the builder validator registration endpoint.
func (c *Client) RegisterValidator(ctx context.Context, svr []*qrysmpb.SignedValidatorRegistrationV1) error {
	ctx, span := trace.StartSpan(ctx, "builder.client.RegisterValidator")
	defer span.End()
	span.AddAttributes(trace.Int64Attribute("num_reqs", int64(len(svr))))

	if len(svr) == 0 {
		err := errors.Wrap(errMalformedRequest, "empty validator registration list")
		tracing.AnnotateError(span, err)
		return err
	}
	vs := make([]*shared.SignedValidatorRegistration, len(svr))
	for i := range svr {
		svrJson, err := shared.SignedValidatorRegistrationFromConsensus(svr[i])
		if err != nil {
			return errors.Wrapf(err, "failed to encode to SignedValidatorRegistration at index %d", i)
		}
		vs[i] = svrJson
	}
	body, err := json.Marshal(vs)
	if err != nil {
		err := errors.Wrap(err, "error encoding the SignedValidatorRegistration value body in RegisterValidator")
		tracing.AnnotateError(span, err)
		return err
	}

	_, err = c.do(ctx, http.MethodPost, postRegisterValidatorPath, bytes.NewBuffer(body))
	return err
}

// SubmitBlindedBlock calls the builder API endpoint that binds the validator to the builder and submits the block.
// The response is the full execution payload used to create the blinded block.
func (c *Client) SubmitBlindedBlock(ctx context.Context, sb interfaces.ReadOnlySignedBeaconBlock) (interfaces.ExecutionData, error) {
	if !sb.IsBlinded() {
		return nil, errNotBlinded
	}
	switch sb.Version() {
	case version.Zond:
		psb, err := sb.PbBlindedZondBlock()
		if err != nil {
			return nil, errors.Wrapf(err, "could not get protobuf block")
		}
		b, err := shared.SignedBlindedBeaconBlockZondFromConsensus(&qrysmpb.SignedBlindedBeaconBlockZond{Block: psb.Block, Signature: bytesutil.SafeCopyBytes(psb.Signature)})
		if err != nil {
			return nil, errors.Wrapf(err, "could not convert SignedBlindedBeaconBlockZond to json marshalable type")
		}
		body, err := json.Marshal(b)
		if err != nil {
			return nil, errors.Wrap(err, "error encoding the SignedBlindedBeaconBlockZond value body in SubmitBlindedBlockZond")
		}
		versionOpt := func(r *http.Request) {
			r.Header.Add("Qrl-Consensus-Version", version.String(version.Zond))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json")
		}
		rb, err := c.doWithMaxBodySize(ctx, http.MethodPost, postBlindedBeaconBlockPath, bytes.NewBuffer(body), maxExecutionPayloadResponseSize, versionOpt)

		if err != nil {
			return nil, errors.Wrap(err, "error posting the SignedBlindedBeaconBlockZond to the builder api")
		}
		ep := &ExecPayloadResponseZond{}
		if err := json.Unmarshal(rb, ep); err != nil {
			return nil, errors.Wrap(err, "error unmarshaling the builder SubmitBlindedBlockZond response")
		}
		if strings.ToLower(ep.Version) != version.String(version.Zond) {
			return nil, errors.New("not a zond payload")
		}
		p, err := ep.ToProto()
		if err != nil {
			return nil, errors.Wrapf(err, "could not extract proto message from payload")
		}
		payload, err := blocks.WrappedExecutionPayloadZond(p, 0)
		if err != nil {
			return nil, errors.Wrapf(err, "could not wrap execution payload in interface")
		}
		return payload, nil
	default:
		return nil, fmt.Errorf("unsupported block version %s", version.String(sb.Version()))
	}
}

// Status asks the remote builder server for a health check. A response of 200 with an empty body is the success/healthy
// response, and an error response may have an error message. This method will return a nil value for error in the
// happy path, and an error with information about the server response body for a non-200 response.
func (c *Client) Status(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodGet, getStatus, nil)
	return err
}

func non200Err(response *http.Response) error {
	bodyBytes, err := io.ReadAll(io.LimitReader(response.Body, client.MaxErrBodySize))
	var errMessage ErrorMessage
	var body string
	if err != nil {
		body = "(Unable to read response body.)"
	} else {
		body = "response body:\n" + string(bodyBytes)
	}
	msg := fmt.Sprintf("code=%d, url=%s, body=%s", response.StatusCode, response.Request.URL, body)
	switch response.StatusCode {
	case 204:
		log.WithError(ErrNoContent).Debug(msg)
		return ErrNoContent
	case 400:
		if jsonErr := json.Unmarshal(bodyBytes, &errMessage); jsonErr != nil {
			return errors.Wrap(jsonErr, "unable to read response body")
		}
		log.WithError(ErrBadRequest).Debug(msg)
		return errors.Wrap(ErrBadRequest, errMessage.Message)
	case 404:
		if jsonErr := json.Unmarshal(bodyBytes, &errMessage); jsonErr != nil {
			return errors.Wrap(jsonErr, "unable to read response body")
		}
		log.WithError(ErrNotFound).Debug(msg)
		return errors.Wrap(ErrNotFound, errMessage.Message)
	case 500:
		if jsonErr := json.Unmarshal(bodyBytes, &errMessage); jsonErr != nil {
			return errors.Wrap(jsonErr, "unable to read response body")
		}
		log.WithError(ErrNotOK).Debug(msg)
		return errors.Wrap(ErrNotOK, errMessage.Message)
	default:
		log.WithError(ErrNotOK).Debug(msg)
		return errors.Wrap(ErrNotOK, fmt.Sprintf("unsupported error code: %d", response.StatusCode))
	}
}

func covertEndPoint(ep string) network.Endpoint {
	return network.Endpoint{
		Url: ep,
		Auth: network.AuthorizationData{ // Auth is not used for builder.
			Method: authorization.None,
			Value:  "",
		}}
}
