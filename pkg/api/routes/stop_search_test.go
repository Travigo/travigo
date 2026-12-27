package routes

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/elastic/go-elasticsearch/v8"
	"github.com/stretchr/testify/require"
	"github.com/travigo/travigo/pkg/elastic_client"
)

func TestMCPStationSearch(t *testing.T) {
	requests := make(chan string, 1)
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- string(body)
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"hits":{"total":{"value":1},"hits":[{"_source":{"PrimaryIdentifier":"tmr-stop-1","OtherIdentifiers":["gb-crs-CBG"],"PrimaryName":"Cambridge Rail Station","Services":[{"ServiceName":"test"}],"TransportTypes":["Rail"],"Location":{"coordinates":[0.13,52.19]}}}]}}`)
	}))
	defer es.Close()
	old := elastic_client.Client
	defer func() { elastic_client.Client = old }()
	client, err := elasticsearch.NewClient(elasticsearch.Config{Addresses: []string{es.URL}, DisableRetry: true})
	require.NoError(t, err)
	elastic_client.Client = client
	status, body := NewMCPTransport()(t.Context(), "stops.search", nil, url.Values{"name": {"Cambridge railway station"}, "country": {"GB"}, "transport_type": {"Rail"}})
	require.Equal(t, 200, status, string(body))
	require.JSONEq(t, `{"stops":[{"PrimaryIdentifier":"tmr-stop-1","PrimaryName":"Cambridge Rail Station","TransportTypes":["Rail"],"coordinates":[0.13,52.19]}]}`, string(body))
	raw := <-requests
	require.True(t, json.Valid([]byte(raw)))
	for _, part := range []string{`"must"`, `"cambridge rail station"`, `"OtherIdentifiers.keyword":"gb-"`, `"PrimaryIdentifier.keyword":"gb-"`, `"TransportTypes.keyword":["Rail"]`} {
		require.Contains(t, raw, part)
	}
}

func TestBarePlaceSearchIncludesExactStationNames(t *testing.T) {
	query, err := json.Marshal(stopSearchQuery("Cambridge", nil, ""))
	require.NoError(t, err)
	for _, name := range []string{"cambridge rail station", "cambridge station"} {
		require.Contains(t, string(query), `"PrimaryName.keyword":{"boost":35,"case_insensitive":true,"value":"`+name+`"}`)
	}
	require.Contains(t, string(query), "AlternativeNames")
	require.NotContains(t, string(query), "TransportTypes.keyword")
}
