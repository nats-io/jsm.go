// Copyright 2024 The NATS Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gather

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/jsm.go/api"
	"github.com/nats-io/jsm.go/audit/archive"
	"github.com/nats-io/jsm.go/serverdata"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

type EndpointSelection struct {
	ServerEndpoints  bool
	ServerProfiles   bool
	AccountEndpoints bool
	Streams          bool
	Consumers        bool
}

// EndpointCaptureConfig configuration for capturing and tagging server and account endpoints
type EndpointCaptureConfig struct {
	ApiSuffix      string
	TypeTag        *archive.Tag
	UseServerPing  bool
	OptionsBuilder func(accountId string, filter server.EventFilterOptions) any
}

type Configuration struct {
	LogLevel               api.Level
	Timeout                time.Duration
	CPUProfileDuration     time.Duration
	SubszPageSize          int
	TargetPath             string
	Include                EndpointSelection
	ServerEndpointConfigs  []EndpointCaptureConfig
	AccountEndpointConfigs []EndpointCaptureConfig
	ServerProfileNames     []ServerProfile
	Detailed               bool
	Version                string
	ClusterFilter          string
}

// endpointPagingInfo maps a given endpoint's API suffix to the JSON field path that contains
// the array of data elements for that endpoint. This mapping is used to determine if the
// response has reached the paging limit. Additional endpoints that support pagination can be
// added to this map as needed.
var endpointPagingInfo = map[string]string{
	"CONNZ": "data.connections",
	"SUBSZ": "data.subscriptions_list",
	"JSZ":   "data.account_details",
}

type ServerProfile string

const (
	ProfileGoroutine1   ServerProfile = "goroutine_1"
	ProfileGoroutine2   ServerProfile = "goroutine_2"
	ProfileHeap         ServerProfile = "heap"
	ProfileAllocs       ServerProfile = "allocs"
	ProfileMutex        ServerProfile = "mutex"
	ProfileThreadCreate ServerProfile = "threadcreate"
	ProfileBlock        ServerProfile = "block"
	ProfileCPU          ServerProfile = "cpu"
)

var ServerProfiles = []ServerProfile{ProfileGoroutine1, ProfileGoroutine2, ProfileHeap, ProfileAllocs, ProfileMutex, ProfileThreadCreate, ProfileBlock, ProfileCPU}

func NewCaptureConfiguration() *Configuration {
	version := ""
	bi, ok := debug.ReadBuildInfo()
	if ok {
		for _, setting := range bi.Settings {
			if setting.Key == "vcs.revision" {
				version = setting.Value
			}
		}
	}

	return &Configuration{
		Version:            version,
		LogLevel:           api.InfoLevel,
		Timeout:            5 * time.Second,
		CPUProfileDuration: 5 * time.Second,
		SubszPageSize:      4096,
		ServerEndpointConfigs: []EndpointCaptureConfig{
			{
				ApiSuffix: "VARZ",
				TypeTag:   archive.TagServerVars(),
			},
			{
				ApiSuffix: "EXPVARZ",
				TypeTag:   archive.TagServerExpVars(),
			},
			{
				ApiSuffix: "CONNZ",
				TypeTag:   archive.TagServerConnections(),
			},
			{
				ApiSuffix: "ROUTEZ",
				TypeTag:   archive.TagServerRoutes(),
			},
			{
				ApiSuffix: "GATEWAYZ",
				TypeTag:   archive.TagServerGateways(),
			},
			{
				ApiSuffix: "LEAFZ",
				TypeTag:   archive.TagServerLeafs(),
			},
			{
				ApiSuffix: "SUBSZ",
				TypeTag:   archive.TagServerSubs(),
			},
			{
				ApiSuffix: "JSZ",
				TypeTag:   archive.TagServerJetStream(),
			},
			{
				ApiSuffix: "ACCOUNTZ",
				TypeTag:   archive.TagServerAccounts(),
			},
			{
				ApiSuffix: "HEALTHZ",
				TypeTag:   archive.TagServerHealth(),
			},
		},
		AccountEndpointConfigs: []EndpointCaptureConfig{
			{
				ApiSuffix: "CONNZ",
				TypeTag:   archive.TagAccountConnections(),
			},
			{
				ApiSuffix: "LEAFZ",
				TypeTag:   archive.TagAccountLeafs(),
			},
			{
				ApiSuffix: "SUBSZ",
				TypeTag:   archive.TagAccountSubs(),
			},
			{
				ApiSuffix: "INFO",
				TypeTag:   archive.TagAccountInfo(),
			},
			{
				ApiSuffix: "JSZ",
				TypeTag:   archive.TagAccountJetStream(),
			},
			{
				ApiSuffix:     "RAFTZ",
				TypeTag:       archive.TagAccountRaftz(),
				UseServerPing: true,
				OptionsBuilder: func(accountId string, filter server.EventFilterOptions) any {
					return &server.RaftzEventOptions{
						RaftzOptions:       server.RaftzOptions{AccountFilter: accountId},
						EventFilterOptions: filter,
					}
				},
			},
			{
				ApiSuffix:     "IPQUEUESZ",
				TypeTag:       archive.TagAccountIpqueuesz(),
				UseServerPing: true,
				OptionsBuilder: func(accountId string, filter server.EventFilterOptions) any {
					return &server.IpqueueszEventOptions{
						IpqueueszOptions:   server.IpqueueszOptions{Filter: accountId},
						EventFilterOptions: filter,
					}
				},
			},
		},
		ServerProfileNames: []ServerProfile{ProfileGoroutine1, ProfileHeap, ProfileAllocs, ProfileMutex, ProfileThreadCreate, ProfileBlock, ProfileCPU},
		Detailed:           true,
	}
}

type gather struct {
	cfg     *Configuration
	aw      *archive.Writer
	nc      *nats.Conn
	capture *bytes.Buffer
	log     api.Logger

	clusterIndexes map[string]int
}

type streamDetail struct {
	server.StreamDetail
	TimeStamp time.Time `json:"ts"`
}

func (g *gather) start() error {
	ts := time.Now().UTC()

	if g.cfg.TargetPath == "" {
		g.cfg.TargetPath = filepath.Join(os.TempDir(), fmt.Sprintf("audit-archive-%d.zip", ts.Unix()))
	}
	target := g.cfg.TargetPath

	// Create an archive writer
	var err error
	g.aw, err = archive.NewWriter(target)
	if err != nil {
		return fmt.Errorf("failed to create archive: %w", err)
	}
	defer func() {
		// Add the output of this command (so far) to the archive as additional log artifact
		err = g.aw.AddRaw(bytes.NewReader(g.capture.Bytes()), "log", archive.TagSpecial("audit_gather_log"))
		if err != nil {
			g.log.Errorf("Failed to add capture log: %s", err)
		}
		g.capture.Reset()

		err := g.aw.Close()
		if err != nil {
			g.log.Errorf("Failed to close archive: %s", err)
		}
		g.log.Infof("Archive created at: %s", target)
	}()
	g.aw.SetTime(ts)

	// Discover servers, create map with servers info
	serverInfoMap, err := g.discoverServers()

	if err != nil {
		return fmt.Errorf("failed to discover servers: %w", err)
	}

	routes, err := g.discoverRoutes(serverInfoMap)
	if err != nil {
		return fmt.Errorf("failed to discover routes: %w", err)
	}
	g.clusterIndexes = clusterIndexes(serverInfoMap, routes, g.log)

	// Discover accounts, create map with count of server for each account
	accountIdsToServersCountMap, systemAccount, err := g.discoverAccounts(serverInfoMap)
	if err != nil {
		return fmt.Errorf("failed to discover accounts: %w", err)
	}

	// Capture server endpoints
	if g.cfg.Include.ServerEndpoints {
		err := g.captureServerEndpoints(serverInfoMap)
		if err != nil {
			return fmt.Errorf("failed to capture server endpoints: %w", err)
		}
	} else {
		g.log.Infof("Skipping servers endpoints data gathering")
	}

	// Capture server profiles
	if g.cfg.Include.ServerProfiles {
		err := g.captureServerProfiles(serverInfoMap)
		if err != nil {
			return fmt.Errorf("failed to capture server profiles: %w", err)
		}
	} else {
		g.log.Infof("Skipping server profiles gathering")
	}

	// Capture account endpoints
	if g.cfg.Include.AccountEndpoints {
		err := g.captureAccountEndpoints(serverInfoMap, accountIdsToServersCountMap)
		if err != nil {
			return fmt.Errorf("failed to capture account endpoints: %w", err)
		}
	} else {
		g.log.Infof("Skipping accounts endpoints data gathering")
	}

	// Discover and capture streams in each account
	if g.cfg.Include.Streams {
		g.log.Infof("Gathering streams data...")

		for accountId, numServers := range accountIdsToServersCountMap {
			// Skip system account, JetStream is probably not enabled
			if accountId == systemAccount {
				continue
			}
			err := g.captureAccountStreams(serverInfoMap, accountId, numServers)
			if err != nil {
				return fmt.Errorf("failed to capture streams for account %s: %w", accountId, err)
			}
		}
	} else {
		g.log.Infof("Skipping streams data gathering")
	}

	// Capture metadata
	err = g.captureMetadata()
	if err != nil {
		return fmt.Errorf("failed to capture metadata: %w", err)
	}

	return nil
}

// Capture runtime information about the capture
func (g *gather) captureMetadata() error {
	username := "?"
	currentUser, err := user.Current()
	if err != nil {
		g.log.Errorf("Failed to capture username: %s", err)
	} else {
		username = fmt.Sprintf("%s (%s)", currentUser.Username, currentUser.Name)
	}

	metadata := &archive.AuditMetadata{
		Timestamp:              time.Now().UTC(),
		ConnectedServerName:    g.nc.ConnectedServerName(),
		ConnectedServerVersion: g.nc.ConnectedServerVersion(),
		ConnectURL:             g.nc.ConnectedUrlRedacted(),
		UserName:               username,
		Version:                g.cfg.Version,
	}

	err = g.aw.Add(&metadata, archive.TagSpecial("audit_gather_metadata"))
	if err != nil {
		return fmt.Errorf("failed to save metadata: %w", err)
	}

	return nil
}

// Discover streams in given account, and capture info for each one
func (g *gather) captureAccountStreams(serverInfoMap map[string]*server.ServerInfo, accountId string, numServers int) error {
	jszOptions := server.JszEventOptions{
		JSzOptions: server.JSzOptions{
			Account:        accountId,
			Streams:        true,
			Consumer:       g.cfg.Include.Consumers,
			Config:         true,
			RaftGroups:     true,
			DirectConsumer: true,
		},
		EventFilterOptions: g.eventFilter(),
	}

	jsInfoResponses := make(map[string]*server.ServerAPIJszResponse, numServers)
	err := serverdata.DoReqAsync(context.TODO(), jszOptions, "$SYS.REQ.SERVER.PING.JSZ", numServers, g.nc, g.cfg.Timeout, g.log, func(b []byte) {
		var apiResponse server.ServerAPIJszResponse
		err := json.Unmarshal(b, &apiResponse)
		if err != nil {
			g.log.Errorf("Failed to deserialize JS info response for account %s: %s", accountId, err)
			return
		}

		if apiResponse.Error != nil {
			g.log.Errorf("Received an error from server %s: (%d) %s", apiResponse.Server.Name, apiResponse.Error.ErrCode, apiResponse.Error.Description)
			return
		}

		serverId, serverName := apiResponse.Server.ID, apiResponse.Server.Name

		// Ignore responses from servers not discovered earlier.
		// We are discarding useful data, but limiting additional collection to a fixed set of nodes
		// simplifies querying and analysis. Could always re-run gather if a new server just joined.
		if _, serverKnown := serverInfoMap[serverId]; !serverKnown {
			g.log.Errorf("Ignoring JS info response from unknown server: %s", serverName)
			return
		}

		if _, isDuplicateResponse := jsInfoResponses[serverId]; isDuplicateResponse {
			g.log.Errorf("Ignoring duplicate JS info response for account %s from server %s", accountId, serverName)
			return
		}

		if len(apiResponse.Data.AccountDetails) == 0 {
			// No account details in response, don't bother saving this
			return
		} else if len(apiResponse.Data.AccountDetails) > 1 {
			// Server will respond with multiple accounts if the one specified in the request is not found
			// https://github.com/nats-io/nats-server/pull/5229
			return
		}

		jsInfoResponses[serverId] = &apiResponse
	})
	if err != nil {
		return fmt.Errorf("failed to retrieve account %s streams: %w", accountId, err)
	}

	streamsSet := make(map[archive.StreamRef]any)

	// Capture stream info from each known replica
	for _, jsInfo := range jsInfoResponses {
		// Cases where len(jsInfo.AccountDetails) != 1 are filtered above
		accountDetail := jsInfo.Data.AccountDetails[0]
		serverName := jsInfo.Server.Name
		domain := jsInfo.Data.Config.Domain
		reportingServer := serverInfoMap[jsInfo.Server.ID]

		for _, streamInfo := range accountDetail.Streams {
			streamName := streamInfo.Name
			ref := archive.StreamRef{Domain: domain, Name: streamName}

			_, streamKnown := streamsSet[ref]
			if !streamKnown {
				g.log.Infof("Discovered stream %s in account %s", ref, accountId)
			}

			clusterTag := archive.TagNoCluster()
			if streamInfo.Cluster != nil && streamInfo.Cluster.Name != "" {
				clusterTag = archive.TagCluster(streamInfo.Cluster.Name)
			}

			tags := []*archive.Tag{
				archive.TagAccount(accountId),
				archive.TagServer(serverName),
				clusterTag,
				archive.TagStream(streamName),
				archive.TagStreamInfo(),
			}
			if domain != "" {
				tags = append(tags, archive.TagDomain(domain))
			}
			if index, numbered := g.clusterIndexes[reportingServer.ID]; numbered && clusterTag.Value == reportingServer.Cluster {
				tags = append(tags, archive.TagClusterIndex(index))
			}

			err = g.aw.Add(&streamDetail{StreamDetail: streamInfo, TimeStamp: jsInfo.Data.Now}, tags...)
			if err != nil {
				return fmt.Errorf("failed to add stream %s info to archive: %w", streamName, err)
			}

			streamsSet[ref] = nil
		}
	}

	g.log.Infof("Discovered %d streams in account %s", len(streamsSet), accountId)

	return nil
}

// Capture configured endpoints for each known account
func (g *gather) captureAccountEndpoints(serverInfoMap map[string]*server.ServerInfo, accountIdsToServersCountMap map[string]int) error {
	capturedCount := 0
	connzPageLimit := 1024
	g.log.Infof("Querying %d endpoints for %d known accounts...", len(g.cfg.AccountEndpointConfigs), len(accountIdsToServersCountMap))

	for accountId, serversCount := range accountIdsToServersCountMap {
		for _, endpoint := range g.cfg.AccountEndpointConfigs {
			var subject string
			var opts any

			if endpoint.UseServerPing {
				subject = fmt.Sprintf("$SYS.REQ.SERVER.PING.%s", endpoint.ApiSuffix)
				if endpoint.OptionsBuilder != nil {
					opts = endpoint.OptionsBuilder(accountId, g.eventFilter())
				}
			} else {
				subject = fmt.Sprintf("$SYS.REQ.ACCOUNT.%s.%s", accountId, endpoint.ApiSuffix)
				opts = g.eventFilter()
				if endpoint.ApiSuffix == "CONNZ" {
					opts = server.ConnzEventOptions{
						ConnzOptions:       server.ConnzOptions{Limit: connzPageLimit},
						EventFilterOptions: g.eventFilter(),
					}
				}
			}

			endpointResponses := make(map[string]io.Reader, serversCount)
			morePages := map[string]bool{}

			err := serverdata.DoReqAsync(context.TODO(), opts, subject, serversCount, g.nc, g.cfg.Timeout, g.log, func(b []byte) {
				var apiResponse server.ServerAPIResponse
				err := json.Unmarshal(b, &apiResponse)
				if err != nil {
					g.log.Errorf("Failed to deserialize %s response for account %s: %s", endpoint.ApiSuffix, accountId, err)
					return
				}

				if apiResponse.Error != nil {
					g.log.Errorf("Received an error from server %s: (%d) %s", apiResponse.Server.Name, apiResponse.Error.ErrCode, apiResponse.Error.Description)
					return
				}

				serverId := apiResponse.Server.ID

				// Ignore responses from servers not discovered earlier.
				// We are discarding useful data, but limiting additional collection to a fixed set of nodes
				// simplifies querying and analysis. Could always re-run gather if a new server just joined.
				if _, serverKnown := serverInfoMap[serverId]; !serverKnown {
					g.log.Errorf("Ignoring account %s response from unknown server: %s", endpoint.ApiSuffix, serverId)
					return
				}

				buff := bytes.NewBuffer([]byte{})
				err = json.Indent(buff, b, "", "  ")
				if err != nil {
					g.log.Errorf("Failed to indent %s response for account %s: %s", endpoint.ApiSuffix, accountId, err)
					return
				}

				if _, isDuplicateResponse := endpointResponses[serverId]; isDuplicateResponse {
					g.log.Errorf("Ignoring duplicate account %s response from server %s", endpoint.ApiSuffix, apiResponse.Server.Name)
					return
				}

				endpointResponses[serverId] = buff

				if endpoint.ApiSuffix == "CONNZ" && !endpoint.UseServerPing {
					var cz server.ServerAPIConnzResponse
					if json.Unmarshal(b, &cz) == nil && cz.Data != nil && len(cz.Data.Conns) >= connzPageLimit {
						morePages[serverId] = true
					}
				}
			})
			if err != nil {
				g.log.Errorf("Failed to request %s for account %s: %s", endpoint.ApiSuffix, accountId, err)
				continue
			}

			// Store all responses for this account endpoint
			for serverId, endpointResponse := range endpointResponses {
				tags := append(g.serverTags(serverInfoMap[serverId]), archive.TagAccount(accountId), endpoint.TypeTag)

				err = g.aw.AddRaw(endpointResponse, "json", tags...)
				if err != nil {
					return fmt.Errorf("failed to add response to %s to archive: %w", subject, err)
				}

				capturedCount += 1
			}

			for serverId := range morePages {
				captured, err := g.captureAccountConnzPages(serverInfoMap[serverId], accountId, endpoint.TypeTag, connzPageLimit)
				capturedCount += captured
				if err != nil {
					g.log.Errorf("Failed to page CONNZ for account %s on server %s: %s", accountId, serverInfoMap[serverId].Name, err)
				}
			}
		}
	}

	g.log.Infof("Captured %d endpoint responses from %d accounts", capturedCount, len(accountIdsToServersCountMap))

	return nil
}

func (g *gather) captureAccountConnzPages(info *server.ServerInfo, accountId string, typeTag *archive.Tag, pageLimit int) (int, error) {
	subject := fmt.Sprintf("$SYS.REQ.SERVER.%s.CONNZ", info.ID)
	tags := append(g.serverTags(info), archive.TagAccount(accountId), typeTag)
	captured := 0

	for offset := pageLimit; ; offset += pageLimit {
		opts := server.ConnzEventOptions{ConnzOptions: server.ConnzOptions{Account: accountId, Offset: offset, Limit: pageLimit}}
		responses, err := serverdata.DoReq(context.TODO(), opts, subject, 1, g.nc, g.cfg.Timeout, g.log)
		if err != nil {
			return captured, err
		}
		if len(responses) != 1 {
			return captured, fmt.Errorf("no response for offset %d", offset)
		}

		var cz server.ServerAPIConnzResponse
		if err := json.Unmarshal(responses[0], &cz); err != nil {
			return captured, err
		}
		if cz.Error != nil {
			return captured, fmt.Errorf("(%d) %s", cz.Error.ErrCode, cz.Error.Description)
		}

		buff := new(bytes.Buffer)
		if err := json.Indent(buff, responses[0], "", "  "); err != nil {
			return captured, err
		}
		if err := g.aw.AddRaw(buff, "json", tags...); err != nil {
			return captured, err
		}
		captured++

		if cz.Data == nil || len(cz.Data.Conns) < pageLimit {
			return captured, nil
		}
	}
}

func (g *gather) serverTags(info *server.ServerInfo) []*archive.Tag {
	tags := []*archive.Tag{archive.TagServer(info.Name), archive.TagNoCluster()}
	if info.Cluster != "" {
		tags[1] = archive.TagCluster(info.Cluster)
	}
	if info.Domain != "" {
		tags = append(tags, archive.TagDomain(info.Domain))
	}
	if index, numbered := g.clusterIndexes[info.ID]; numbered {
		tags = append(tags, archive.TagClusterIndex(index))
	}
	return tags
}

// Capture configured profiles for each known server
func (g *gather) captureServerProfiles(serverInfoMap map[string]*server.ServerInfo) error {
	g.log.Infof("Capturing %d profiles on %d known servers...", len(g.cfg.ServerProfileNames), len(serverInfoMap))

	capturedCount := 0

	for serverId, serverInfo := range serverInfoMap {
		serverName := serverInfo.Name

		for _, profile := range g.cfg.ServerProfileNames {
			name, debug := serverdata.SplitProfileName(string(profile))
			subject := fmt.Sprintf("$SYS.REQ.SERVER.%s.PROFILEZ", serverId)
			payload := server.ProfilezOptions{
				Name:  name,
				Debug: debug,
			}

			reqTimeout := g.cfg.Timeout
			if profile == ProfileCPU {
				payload.Duration = g.cfg.CPUProfileDuration
				reqTimeout = g.cfg.CPUProfileDuration + g.cfg.Timeout
			}

			responses, err := serverdata.DoReq(context.TODO(), payload, subject, 1, g.nc, reqTimeout, g.log)
			if err != nil {
				g.log.Errorf("Failed to request %v (%d) profile from server %s: %s", profile, debug, serverName, err)
				continue
			}

			if len(responses) != 1 {
				g.log.Errorf("Unexpected number of responses to %v profile from server %s: %d", profile, serverName, len(responses))
				continue
			}

			responseBytes := responses[0]

			var apiResponse struct {
				Server *server.ServerInfo     `json:"server"`
				Data   *server.ProfilezStatus `json:"data,omitempty"`
				Error  *server.ApiError       `json:"error,omitempty"`
			}

			if err = json.Unmarshal(responseBytes, &apiResponse); err != nil {
				g.log.Errorf("Failed to deserialize %v profile response from server %s: %s", profile, serverName, err)
				continue
			}
			if apiResponse.Error != nil {
				g.log.Errorf("Failed to retrieve %v profile from server %s: %s", profile, serverName, apiResponse.Error.Description)
				continue
			}

			profileStatus := apiResponse.Data
			if profileStatus == nil {
				g.log.Errorf("Missing profile data in response from server %s for profile %v", serverName, profile)
				continue
			}
			if profileStatus.Error != "" {
				g.log.Errorf("Failed to retrieve %v profile from server %s: %s", profile, serverName, profileStatus.Error)
				continue
			}

			tags := append(g.serverTags(serverInfo), archive.TagServerProfile(), archive.TagProfileName(string(profile)))

			err = g.aw.AddRaw(bytes.NewReader(profileStatus.Profile), "prof", tags...)
			if err != nil {
				return fmt.Errorf("failed to add %s profile from to archive: %w", profile, err)
			}

			capturedCount += 1
		}
	}

	g.log.Infof("Captured %d server profiles from %d servers", capturedCount, len(serverInfoMap))

	return nil
}

func (g *gather) hasNextPage(endpoint string, decoded map[string]any, pageLimit int) (bool, error) {
	jsonPath, pathKnown := endpointPagingInfo[endpoint]
	if !pathKnown {
		g.log.Debugf("no paging info configured for endpoint: %s", endpoint)
		return false, nil
	}

	currentNode := any(decoded)
	for _, segment := range strings.Split(jsonPath, ".") {
		objectNode, isObject := currentNode.(map[string]any)
		if !isObject {
			return false, fmt.Errorf("expected object at path segment %q in %s, but got %T", segment, endpoint, currentNode)
		}

		nextNode, exists := objectNode[segment]
		if !exists {
			// The server omits empty lists, so an absent key is an empty page
			g.log.Debugf("paging check for %s: key %q absent, treating as empty page", endpoint, segment)
			return false, nil
		}
		currentNode = nextNode
	}

	arrayNode, isArray := currentNode.([]any)
	if !isArray {
		return false, fmt.Errorf("expected array at end of path in %s, but got %T", endpoint, currentNode)
	}

	hasReachedPageLimit := len(arrayNode) >= pageLimit
	g.log.Debugf("paging check for %s: array length = %d, page limit = %d", endpoint, len(arrayNode), pageLimit)
	return hasReachedPageLimit, nil
}

func (g *gather) buildServerOptions(apiSuffix string, offset, limit int) any {
	if !g.cfg.Detailed {
		return nil
	}

	switch apiSuffix {
	case "CONNZ":
		return &server.ConnzOptions{
			Subscriptions:       true,
			SubscriptionsDetail: true,
			Offset:              offset,
			Limit:               limit,
		}
	case "GATEWAYZ":
		return server.GatewayzOptions{
			Accounts:                   true,
			AccountSubscriptions:       true,
			AccountSubscriptionsDetail: true,
		}
	case "HEALTHZ":
		return server.HealthzOptions{
			Details: true,
		}
	case "JSZ":
		return server.JSzOptions{
			Accounts:   true,
			Streams:    true,
			Consumer:   g.cfg.Include.Consumers,
			Config:     true,
			RaftGroups: true,
			Offset:     offset,
			Limit:      limit,
		}
	case "LEAFZ":
		return server.LeafzOptions{
			Subscriptions: true,
		}
	case "ROUTEZ":
		return server.RoutezOptions{
			Subscriptions:       true,
			SubscriptionsDetail: true,
		}
	case "SUBSZ":
		return server.SubszOptions{
			Subscriptions: true,
			Offset:        offset,
			Limit:         limit,
		}
	default:
		return nil
	}
}

func (g *gather) captureServerEndpoints(serverInfoMap map[string]*server.ServerInfo) error {
	if g.aw == nil {
		return fmt.Errorf("no archive writer supplied")
	}

	g.log.Infof("Querying %d endpoints on %d known servers...", len(g.cfg.ServerEndpointConfigs), len(serverInfoMap))
	capturedCount := 0

	for serverId, serverInfo := range serverInfoMap {
		serverName := serverInfo.Name

		for _, endpoint := range g.cfg.ServerEndpointConfigs {
			if endpoint.ApiSuffix == "JSZ" && !serverInfo.JetStream {
				g.log.Infof("Server %s does not have jetstream enabled - skipping JSZ endpoint", serverName)
				continue
			}

			subject := fmt.Sprintf("$SYS.REQ.SERVER.%s.%s", serverId, endpoint.ApiSuffix)
			offset := 0
			pageLimit := 1024
			if endpoint.ApiSuffix == "SUBSZ" {
				pageLimit = g.cfg.SubszPageSize
			}

			for {
				opts := g.buildServerOptions(endpoint.ApiSuffix, offset, pageLimit)

				responses, err := serverdata.DoReq(context.TODO(), opts, subject, 1, g.nc, g.cfg.Timeout, g.log)
				if err != nil {
					g.log.Errorf("Failed to request %s from server %s: %s", endpoint.ApiSuffix, serverName, err)
					break
				}
				if len(responses) != 1 {
					g.log.Errorf("Unexpected number of responses to %s from server %s: %d", endpoint.ApiSuffix, serverName, len(responses))
					break
				}

				responseBytes := responses[0]

				// Decode once; reused for error check, pretty-print, and paging check
				var decoded map[string]any
				if err := json.Unmarshal(responseBytes, &decoded); err != nil {
					g.log.Errorf("Failed to deserialize %s response from server %s: %s", endpoint.ApiSuffix, serverName, err)
					break
				}
				if errField := decoded["error"]; errField != nil {
					if errMap, ok := errField.(map[string]any); ok {
						code, _ := errMap["err_code"].(float64)
						desc, _ := errMap["description"].(string)
						g.log.Errorf("Received error from server %s: (%d) %s", serverName, int(code), desc)
					}
					break
				}

				// Pretty-print JSON
				buff := new(bytes.Buffer)
				if err := json.Indent(buff, responseBytes, "", "  "); err != nil {
					g.log.Errorf("Failed to indent %s response from server %s: %s", endpoint.ApiSuffix, serverName, err)
					break
				}

				// Tags for this artifact
				tags := append(g.serverTags(serverInfo), endpoint.TypeTag)

				if err := g.aw.AddRaw(buff, "json", tags...); err != nil {
					return fmt.Errorf("failed to add endpoint %s response to archive: %w", subject, err)
				}
				capturedCount++

				// Only paginate when pagination options were actually sent with the request;
				// if opts is nil no offset/limit was included and re-requesting would loop forever.
				if opts == nil {
					break
				}

				g.log.Debugf("Checking paging for endpoint %s", endpoint.ApiSuffix)
				hasMore, err := g.hasNextPage(endpoint.ApiSuffix, decoded, pageLimit)
				if err != nil {
					g.log.Errorf("Failed to check pagination for %s from server %s: %s", endpoint.ApiSuffix, serverName, err)
					break
				}
				if !hasMore {
					break
				}
				offset += pageLimit
			}
		}
	}

	g.log.Infof("Captured %d endpoint responses from %d servers", capturedCount, len(serverInfoMap))
	return nil
}

// Discover accounts by broadcasting a PING and then collecting responses
func (g *gather) discoverAccounts(serverInfoMap map[string]*server.ServerInfo) (map[string]int, string, error) {
	if len(serverInfoMap) == 0 {
		g.log.Infof("No servers discovered, skipping account discovery")
		return map[string]int{}, "", nil
	}

	// Broadcast PING.ACCOUNTZ to discover (active) accounts
	// N.B. Inactive accounts (no connections) cannot be discovered this way
	g.log.Infof("Broadcasting PING to discover accounts... ")
	var accountIdsToServersCountMap = make(map[string]int)
	var systemAccount = ""
	opts := server.AccountzEventOptions{EventFilterOptions: g.eventFilter()}
	err := serverdata.DoReqAsync(context.TODO(), opts, "$SYS.REQ.SERVER.PING.ACCOUNTZ", len(serverInfoMap), g.nc, g.cfg.Timeout, g.log, func(b []byte) {
		var apiResponse server.ServerAPIAccountzResponse
		err := json.Unmarshal(b, &apiResponse)
		if err != nil {
			g.log.Errorf("Failed to deserialize accounts response, ignoring: %v", err)
			return
		}

		serverId, serverName := apiResponse.Server.ID, apiResponse.Server.Name

		// Ignore responses from servers not discovered earlier.
		// We are discarding useful data, but limiting additional collection to a fixed set of nodes
		// simplifies querying and analysis. Could always re-run gather if a new server just joined.
		if _, serverKnown := serverInfoMap[serverId]; !serverKnown {
			g.log.Errorf("Ignoring accounts response from unknown server: %s", serverName)
			return
		}

		if apiResponse.Error != nil {
			g.log.Errorf("Received an error from server %s: (%d) %s", apiResponse.Server.Name, apiResponse.Error.ErrCode, apiResponse.Error.Description)
			return
		}

		g.log.Infof("Discovered %d accounts on server %s", len(apiResponse.Data.Accounts), serverName)

		// Track how many servers known any given account
		for _, accountId := range apiResponse.Data.Accounts {
			_, accountKnown := accountIdsToServersCountMap[accountId]
			if !accountKnown {
				accountIdsToServersCountMap[accountId] = 0
			}
			accountIdsToServersCountMap[accountId] += 1
		}

		// Track system account (normally, only one for the entire ensemble)
		if apiResponse.Data.SystemAccount == "" {
			g.log.Errorf("Server %s system account is not set", serverName)
		} else if systemAccount == "" {
			systemAccount = apiResponse.Data.SystemAccount
			g.log.Infof("Discovered system account name: %s", systemAccount)
		} else if systemAccount != apiResponse.Data.SystemAccount {
			// This should not happen under normal circumstances!
			g.log.Errorf("Multiple system accounts detected (%s, %s)", systemAccount, apiResponse.Data.SystemAccount)
		}
	})
	if err != nil {
		return nil, "", fmt.Errorf("failed to discover accounts: %w", err)
	}

	g.log.Infof("Discovered %d accounts over %d servers", len(accountIdsToServersCountMap), len(serverInfoMap))

	return accountIdsToServersCountMap, systemAccount, nil
}

func (g *gather) eventFilter() server.EventFilterOptions {
	return server.EventFilterOptions{Cluster: g.cfg.ClusterFilter, ExactMatch: true}
}

func (g *gather) discoverServers() (map[string]*server.ServerInfo, error) {
	var serverInfoMap = make(map[string]*server.ServerInfo)

	g.log.Infof("Broadcasting PING to discover servers... (this may take a few seconds)")
	err := serverdata.DoReqAsync(context.TODO(), nil, "$SYS.REQ.SERVER.PING", doReqAsyncWaitFullTimeoutInterval, g.nc, g.cfg.Timeout, g.log, func(b []byte) {
		var apiResponse server.ServerAPIResponse
		if err := json.Unmarshal(b, &apiResponse); err != nil {
			g.log.Errorf("Failed to deserialize PING response: %s", err)
			return
		}

		if apiResponse.Error != nil {
			g.log.Errorf("Received an error from server %s: (%d) %s", apiResponse.Server.Name, apiResponse.Error.ErrCode, apiResponse.Error.Description)
			return
		}

		serverId, serverName, clusterName := apiResponse.Server.ID, apiResponse.Server.Name, apiResponse.Server.Cluster

		//Filter out servers not in the specified cluster
		if g.cfg.ClusterFilter != "" && clusterName != g.cfg.ClusterFilter {
			return
		}

		_, exists := serverInfoMap[apiResponse.Server.ID]
		if exists {
			g.log.Errorf("Duplicate server %s (%s) response to PING, ignoring", serverId, serverName)
			return
		}

		serverInfoMap[serverId] = apiResponse.Server
		g.log.Infof("Discovered server '%s' (%s)", serverName, serverId)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to gather server responses: %w", err)
	}
	g.log.Infof("Discovered %d servers", len(serverInfoMap))
	return serverInfoMap, nil
}

// discoverRoutes maps each server ID to the IDs of the servers it has routes to
func (g *gather) discoverRoutes(serverInfoMap map[string]*server.ServerInfo) (map[string][]string, error) {
	routes := make(map[string][]string, len(serverInfoMap))
	opts := server.RoutezEventOptions{EventFilterOptions: g.eventFilter()}

	err := serverdata.DoReqAsync(context.TODO(), opts, "$SYS.REQ.SERVER.PING.ROUTEZ", len(serverInfoMap), g.nc, g.cfg.Timeout, g.log, func(b []byte) {
		var apiResponse server.ServerAPIRoutezResponse
		if err := json.Unmarshal(b, &apiResponse); err != nil {
			g.log.Errorf("Failed to deserialize ROUTEZ response: %s", err)
			return
		}
		if apiResponse.Error != nil {
			g.log.Errorf("Received an error from server %s: (%d) %s", apiResponse.Server.Name, apiResponse.Error.ErrCode, apiResponse.Error.Description)
			return
		}
		remotes := []string{}
		if apiResponse.Data != nil {
			for _, route := range apiResponse.Data.Routes {
				remotes = append(remotes, route.RemoteID)
			}
		}
		routes[apiResponse.Server.ID] = remotes
	})
	if err != nil {
		return nil, fmt.Errorf("failed to gather routes: %w", err)
	}

	return routes, nil
}

// clusterIndexes numbers, per server ID, the clusters that share a domain and cluster name.
//
// The servers of one cluster route to each other, so a domain and cluster name that covers more than one connected
// group of servers is several clusters, which get numbered. A standalone server with leafnode remotes takes its
// server name as its cluster name, so standalone sites that share a server name are numbered the same way. Server
// names are unique within one cluster because servers refuse routes between duplicate names.
func clusterIndexes(serverInfoMap map[string]*server.ServerInfo, routes map[string][]string, log api.Logger) map[string]int {
	indexes := make(map[string]int)

	parent := make(map[string]string, len(serverInfoMap))
	var find func(string) string
	find = func(id string) string {
		if parent[id] == id {
			return id
		}
		parent[id] = find(parent[id])
		return parent[id]
	}
	for id := range serverInfoMap {
		parent[id] = id
	}
	for id, remotes := range routes {
		if _, known := parent[id]; !known {
			continue
		}
		for _, remote := range remotes {
			if _, known := parent[remote]; !known {
				continue
			}
			parent[find(remote)] = find(id)
		}
	}

	clusters := make(map[archive.ClusterRef]map[string][]*server.ServerInfo)
	for id, info := range serverInfoMap {
		if info.Cluster == "" {
			continue
		}
		key := archive.ClusterRef{Domain: info.Domain, Name: info.Cluster}
		if clusters[key] == nil {
			clusters[key] = make(map[string][]*server.ServerInfo)
		}
		root := find(id)
		clusters[key][root] = append(clusters[key][root], info)
	}

	for key, components := range clusters {
		if len(components) < 2 {
			continue
		}

		for _, members := range components {
			slices.SortFunc(members, compareMembers)
		}
		ordered := slices.SortedFunc(maps.Values(components), compareComponents)
		log.Warnf("Cluster name %s is used by %d clusters that are not routed to each other, numbering them in the archive", key, len(ordered))
		var unrouted []*server.ServerInfo
		for i, members := range ordered {
			log.Warnf("  %s #%d: %s", key.Name, i, strings.Join(memberLabels(members), ", "))
			for _, info := range members {
				indexes[info.ID] = i
				if _, replied := routes[info.ID]; !replied {
					unrouted = append(unrouted, info)
				}
			}
		}
		if len(unrouted) > 0 {
			log.Warnf("  No ROUTEZ reply from %s, the numbering of %s may split one cluster", strings.Join(memberLabels(unrouted), ", "), key)
		}
	}

	return indexes
}

func compareMembers(a, b *server.ServerInfo) int {
	return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
}

func compareComponents(a, b []*server.ServerInfo) int {
	byName := slices.CompareFunc(a, b, func(x, y *server.ServerInfo) int { return strings.Compare(x.Name, y.Name) })
	return cmp.Or(byName, strings.Compare(lowestID(a), lowestID(b)))
}

func lowestID(members []*server.ServerInfo) string {
	lowest := members[0].ID
	for _, info := range members[1:] {
		lowest = min(lowest, info.ID)
	}
	return lowest
}

func memberLabels(members []*server.ServerInfo) []string {
	labels := make([]string, len(members))
	for i, info := range members {
		labels[i] = archive.ServerLabel(info.Name, info.ID)
	}
	return labels
}

func Gather(nc *nats.Conn, conf *Configuration) error {
	if conf.Include.ServerProfiles {
		var profiles []ServerProfile
		for _, profile := range conf.ServerProfileNames {
			if !slices.Contains(ServerProfiles, profile) {
				return fmt.Errorf("unknown server profile %q, valid profiles are %v", profile, ServerProfiles)
			}
			if !slices.Contains(profiles, profile) {
				profiles = append(profiles, profile)
			}
		}
		conf.ServerProfileNames = profiles
	}

	// the server rejects cpu profiles outside this range
	capturesCPU := conf.Include.ServerProfiles && slices.Contains(conf.ServerProfileNames, ProfileCPU)
	if capturesCPU && (conf.CPUProfileDuration <= 0 || conf.CPUProfileDuration > 15*time.Second) {
		return fmt.Errorf("cpu profile duration must be more than 0s and at most 15s, got %s", conf.CPUProfileDuration)
	}

	capturesSubsz := conf.Include.ServerEndpoints && conf.Detailed && slices.ContainsFunc(conf.ServerEndpointConfigs, func(e EndpointCaptureConfig) bool {
		return e.ApiSuffix == "SUBSZ"
	})
	if capturesSubsz && conf.SubszPageSize <= 0 {
		return fmt.Errorf("subsz page size must be more than 0, got %d", conf.SubszPageSize)
	}

	var captureLogBuffer bytes.Buffer

	g := &gather{
		cfg:     conf,
		nc:      nc,
		capture: &captureLogBuffer,
		log:     newLogger(&captureLogBuffer, conf.LogLevel),
	}

	return g.start()
}

// doReqAsyncWaitFullTimeoutInterval special value to be passed as `waitFor` argument of doReqAsync to turn off
// "adaptive" timeout and wait for the full interval
const doReqAsyncWaitFullTimeoutInterval = -1
