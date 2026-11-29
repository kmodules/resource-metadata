/*
Copyright AppsCode Inc. and Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package identity

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"

	kmapi "kmodules.xyz/client-go/api/v1"
	clustermeta "kmodules.xyz/client-go/cluster"
	identityapi "kmodules.xyz/resource-metadata/apis/identity/v1alpha1"

	"go.bytebuilders.dev/license-verifier/info"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/klog/v2"
	"moul.io/http2curl/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Client struct {
	baseURL string
	token   string
	caCert  []byte
	client  *http.Client

	kc client.Reader
}

// NewDefaultClient returns a Client wired to the production appscode.com
// endpoint with no token and no controller-runtime client. It is intended
// for one-shot callers (e.g. audit) that only need to hit the public
// register endpoint and supply the cluster UID themselves; methods that
// touch c.kc will panic on a Client created this way.
func NewDefaultClient() *Client {
	return &Client{
		client: http.DefaultClient,
	}
}

func NewClient(baseURL, token string, caCert []byte, kc client.Reader) (*Client, error) {
	c := &Client{
		baseURL: baseURL,
		token:   token,
		caCert:  caCert,
		kc:      kc,
	}
	if len(caCert) == 0 {
		u, err := url.Parse(baseURL)
		if err != nil {
			return nil, err
		}
		// use InsecureSkipVerify, if IP address is used for baseURL host
		if ip := net.ParseIP(u.Hostname()); ip != nil && u.Scheme == "https" {
			customTransport := http.DefaultTransport.(*http.Transport).Clone()
			customTransport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
			c.client = &http.Client{Transport: customTransport}
		} else {
			c.client = http.DefaultClient
		}
	} else {
		caCertPool := x509.NewCertPool()
		caCertPool.AppendCertsFromPEM(caCert)

		tlsConfig := &tls.Config{
			RootCAs: caCertPool,
		}
		transport := &http.Transport{TLSClientConfig: tlsConfig}
		c.client = &http.Client{Transport: transport}
	}
	return c, nil
}

func (c *Client) Identify(clusterUID string) (*kmapi.ClusterMetadata, error) {
	md, err := c.identifyV2(clusterUID)
	// A platform without the v2 API answers 404; one in IAM v2_only mode has no v1 route.
	if apierrors.IsNotFound(err) {
		md, err = c.identifyV1(clusterUID)
	}
	return md, err
}

const getClusterIdentityProcedure = "api/v2/akp.cluster.v2.ClusterService/GetClusterIdentity"

type clusterIdentityV2 struct {
	Identity struct {
		UID                  string `json:"uid"`
		Name                 string `json:"name"`
		DisplayName          string `json:"displayName"`
		Provider             string `json:"provider"`
		OwnerID              string `json:"ownerId"`
		OwnerType            string `json:"ownerType"`
		ManagerID            string `json:"managerId"`
		HubClusterID         string `json:"hubClusterId"`
		CloudServiceAuthMode string `json:"cloudServiceAuthMode"`
		License              *struct {
			Distributor string `json:"distributor"`
			Endpoint    string `json:"endpoint"`
			OrgID       string `json:"orgId"`
		} `json:"license"`
	} `json:"identity"`
}

func (c *Client) identifyV2(clusterUID string) (*kmapi.ClusterMetadata, error) {
	u, err := info.APIServerAddress(c.baseURL)
	if err != nil {
		return nil, err
	}
	apiEndpoint := u.String()
	u.Path = path.Join(u.Path, getClusterIdentityProcedure)

	data, err := json.Marshal(map[string]string{"clusterUid": clusterUID})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, u.String(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	body, err := c.do(req, http.MethodPost, identityapi.ResourceClusterIdentities)
	if err != nil {
		return nil, err
	}

	var out clusterIdentityV2
	if err = json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	id := out.Identity
	md := kmapi.ClusterMetadata{
		UID:                  id.UID,
		Name:                 id.Name,
		DisplayName:          id.DisplayName,
		Provider:             kmapi.HostingProvider(id.Provider),
		OwnerID:              id.OwnerID,
		OwnerType:            id.OwnerType,
		APIEndpoint:          apiEndpoint,
		CABundle:             string(c.caCert),
		ManagerID:            id.ManagerID,
		HubClusterID:         id.HubClusterID,
		CloudServiceAuthMode: id.CloudServiceAuthMode,
	}
	if l := id.License; l != nil {
		md.License = &kmapi.LicenseInfo{
			Distributor: kmapi.LicenseDistributor(l.Distributor),
			Endpoint:    l.Endpoint,
			OrgID:       l.OrgID,
		}
	}
	return &md, nil
}

func (c *Client) do(req *http.Request, method, resource string) ([]byte, error) {
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Add("Authorization", "Bearer "+c.token)
	}
	if klog.V(8).Enabled() {
		command, _ := http2curl.GetCurlCommand(req)
		klog.V(8).Infoln(command.String())
	}

	resp, err := c.client.Do(req)
	if err != nil {
		var ce *tls.CertificateVerificationError
		if errors.As(err, &ce) {
			klog.ErrorS(err, "UnverifiedCertificates")
			for _, cert := range ce.UnverifiedCertificates {
				klog.Errorln(string(encodeCertPEM(cert)))
			}
		}
		return nil, err
	}
	defer resp.Body.Close() // nolint:errcheck

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apierrors.NewGenericServerResponse(
			resp.StatusCode,
			method,
			schema.GroupResource{Group: identityapi.GroupName, Resource: resource},
			"",
			string(body),
			0,
			false,
		)
	}
	return body, nil
}

func (c *Client) identifyV1(clusterUID string) (*kmapi.ClusterMetadata, error) {
	u, err := info.APIServerAddress(c.baseURL)
	if err != nil {
		return nil, err
	}
	apiEndpoint := u.String()
	u.Path = path.Join(u.Path, "api/v1/clustersv2/identity", clusterUID)

	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	body, err := c.do(req, http.MethodGet, identityapi.ResourceClusterIdentities)
	if err != nil {
		return nil, err
	}

	var md kmapi.ClusterMetadata
	err = json.Unmarshal(body, &md)
	if err != nil {
		return nil, err
	}

	md.APIEndpoint = apiEndpoint
	md.CABundle = string(c.caCert)

	return &md, nil
}

func (c *Client) GetToken() (*identityapi.InboxTokenRequestResponse, error) {
	id, err := c.GetIdentity()
	if err != nil {
		return nil, err
	}

	resp, err := c.tokenV2(id.Status.Name, id.Status.UID)
	if apierrors.IsNotFound(err) {
		resp, err = c.tokenV1(id.Status.Name, id.Status.UID)
	}
	if err != nil {
		return nil, err
	}
	resp.CABundle = string(c.caCert)
	return resp, nil
}

const issueAgentTokenProcedure = "api/v2/akp.inbox.v2.AgentService/IssueAgentToken"

type issueAgentTokenV2 struct {
	AgentJWTToken string `json:"agentJwtToken"`
}

func (c *Client) tokenV2(clusterName, clusterUID string) (*identityapi.InboxTokenRequestResponse, error) {
	u, err := info.APIServerAddress(c.baseURL)
	if err != nil {
		return nil, err
	}
	u.Path = path.Join(u.Path, issueAgentTokenProcedure)

	data, err := json.Marshal(map[string]string{"clusterName": clusterName, "clusterUid": clusterUID})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, u.String(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	body, err := c.do(req, http.MethodPost, identityapi.ResourceInboxTokenRequests)
	if err != nil {
		return nil, err
	}

	var out issueAgentTokenV2
	if err = json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return &identityapi.InboxTokenRequestResponse{AgentJWTToken: out.AgentJWTToken}, nil
}

func (c *Client) tokenV1(clusterName, clusterUID string) (*identityapi.InboxTokenRequestResponse, error) {
	u, err := info.APIServerAddress(c.baseURL)
	if err != nil {
		return nil, err
	}
	u.Path = path.Join(u.Path, "api/v1/agent", clusterName, clusterUID, "token")

	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	body, err := c.do(req, http.MethodGet, identityapi.ResourceInboxTokenRequests)
	if err != nil {
		return nil, err
	}

	out := &identityapi.InboxTokenRequestResponse{}
	if err = json.Unmarshal(body, out); err != nil {
		return nil, err
	}
	return out, nil
}

// auditRegisterOptions mirrors the payload accepted by the appscode register
// endpoint (api/v1/register). It is duplicated here so that resource-metadata
// does not need to vendor the full license-verifier package.
type auditRegisterOptions struct {
	ClusterUID string `json:"clusterUID"`
	Features   string `json:"features"`
	CACert     []byte `json:"caCert,omitempty"`
	License    []byte `json:"license"`
}

// GetAuditToken resolves the cluster UID via c.kc and then calls
// GetAuditTokenForCluster. Use GetAuditTokenForCluster directly when
// the cluster UID is already known and there is no controller-runtime client
// available.
func (c *Client) GetAuditToken(features string, license []byte) (*identityapi.AuditTokenRequestResponse, error) {
	md, err := clustermeta.ClusterMetadata(c.kc)
	if err != nil {
		return nil, err
	}
	return c.GetAuditTokenForCluster(md.UID, features, license)
}

// GetAuditTokenForCluster posts the supplied license to the appscode
// Register endpoint (v2 RegisterLicensedUser, else api/v1/register) and returns the issued NATS
// subject/server/credential. It does not touch c.kc, so it is safe to call
// on a Client constructed without one.
func (c *Client) GetAuditTokenForCluster(clusterUID, features string, license []byte) (*identityapi.AuditTokenRequestResponse, error) {
	if features == "" {
		features = info.ProductName
	}

	resp, err := c.auditTokenV2(clusterUID, features, license)
	if apierrors.IsNotFound(err) {
		resp, err = c.auditTokenV1(clusterUID, features, license)
	}
	return resp, err
}

const registerLicensedUserProcedure = "api/v2/akp.contract.v2.LicenseService/RegisterLicensedUser"

type registerLicensedUserV2Request struct {
	Cluster  string   `json:"cluster"`
	Features []string `json:"features"`
	License  []byte   `json:"license"`
	CACert   []byte   `json:"caCert"`
}

type registerLicensedUserV2Response struct {
	NatsSubject string   `json:"natsSubject"`
	NatsServers []string `json:"natsServers"`
	Credential  []byte   `json:"credential"`
}

func (c *Client) auditTokenV2(clusterUID, features string, license []byte) (*identityapi.AuditTokenRequestResponse, error) {
	u, err := info.APIServerAddress(c.baseURL)
	if err != nil {
		return nil, err
	}
	u.Path = path.Join(u.Path, registerLicensedUserProcedure)

	data, err := json.Marshal(registerLicensedUserV2Request{
		Cluster:  clusterUID,
		Features: info.ParseFeatures(features),
		License:  license,
		CACert:   []byte(info.LicenseCA),
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, u.String(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	body, err := c.do(req, http.MethodPost, identityapi.ResourceAuditTokenRequests)
	if err != nil {
		return nil, err
	}

	var out registerLicensedUserV2Response
	if err = json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	// v1's natsServer was the first of the addresses v2 returns as natsServers.
	if len(out.NatsServers) == 0 {
		return nil, errors.New("RegisterLicensedUser returned no NATS servers")
	}
	return &identityapi.AuditTokenRequestResponse{
		NatsConfig: identityapi.NatsConfig{
			Subject: out.NatsSubject,
			Server:  out.NatsServers[0],
		},
		Credential: out.Credential,
	}, nil
}

func (c *Client) auditTokenV1(clusterUID, features string, license []byte) (*identityapi.AuditTokenRequestResponse, error) {
	data, err := json.Marshal(auditRegisterOptions{
		ClusterUID: clusterUID,
		Features:   features,
		CACert:     []byte(info.LicenseCA),
		License:    license,
	})
	if err != nil {
		return nil, err
	}

	endpoint, err := info.RegistrationAPIEndpoint(c.baseURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	body, err := c.do(req, http.MethodPost, identityapi.ResourceAuditTokenRequests)
	if err != nil {
		return nil, err
	}

	out := &identityapi.AuditTokenRequestResponse{}
	if err = json.Unmarshal(body, out); err != nil {
		return nil, err
	}
	return out, nil
}

const SelfName = "self"

func (c *Client) GetIdentity() (*identityapi.ClusterIdentity, error) {
	md, err := clustermeta.ClusterMetadata(c.kc)
	if err != nil {
		return nil, err
	}
	return &identityapi.ClusterIdentity{
		ObjectMeta: metav1.ObjectMeta{
			UID:        types.UID("cid-" + md.UID),
			Name:       SelfName,
			Generation: 1,
		},
		Status: *md,
	}, nil
}

func encodeCertPEM(cert *x509.Certificate) []byte {
	block := pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Raw,
	}
	return pem.EncodeToMemory(&block)
}
