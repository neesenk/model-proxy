package provider

import (
	"net/http"
	"testing"
)

func TestAqpModelProbeTranslationScopesNoBackendToProbe(t *testing.T) {
	reply := UpstreamReply{Status: http.StatusBadGateway, Body: []byte(`{"type":"error","error":{"type":"api_error","code":"502003","message":"no available service","message_zh":"没有找到匹配的后端服务"}}`)}
	translator := AqpErrorTranslator{}
	got, ok := translator.ClassifyModelProbe(reply)
	if !ok || got.Fault != FaultModelDenied {
		t.Fatalf("ClassifyModelProbe = %+v, %v, want model denied", got, ok)
	}
	if got, ok := translator.TranslateError(reply); ok || got.Fault != FaultNone {
		t.Fatalf("forward TranslateError changed for 502003: %+v, %v", got, ok)
	}

	transient := UpstreamReply{Status: http.StatusServiceUnavailable, Body: []byte(`{"error":{"message":"No available capacity was found for the model"}}`)}
	if got, ok := translator.ClassifyModelProbe(transient); ok || got.Fault != FaultNone {
		t.Fatalf("503 capacity must stay transient, got %+v, %v", got, ok)
	}
}

func TestStaticProviderModelProbeTranslationRequiresCompassHost(t *testing.T) {
	reply := UpstreamReply{Status: http.StatusBadGateway, Body: []byte(`{"error":{"code":"502003","message":"no available service"}}`)}
	compass := &StaticProvider{cfg: &Config{OpenAIBaseURL: "https://compass.llm.shopee.io/compass-api/v1"}}
	got, ok := compass.ClassifyModelProbe(reply)
	if !ok || got.Fault != FaultModelDenied {
		t.Fatalf("compass static translation = %+v, %v, want model denied", got, ok)
	}
	other := &StaticProvider{cfg: &Config{OpenAIBaseURL: "https://api.example.com/v1"}}
	if got, ok := other.ClassifyModelProbe(reply); ok || got.Fault != FaultNone {
		t.Fatalf("non-compass static provider inherited 502 denial: %+v, %v", got, ok)
	}
}

func TestAqpModelProbeTranslationReadsProtocolEntitlement(t *testing.T) {
	for _, body := range []string{
		`{"error":{"code":"AccessDenied","message":"model m does not have access to responses api"}}`,
		`{"error":{"message":"You are not allowed to sample from this model"}}`,
	} {
		reply := UpstreamReply{Status: http.StatusForbidden, Body: []byte(body)}
		got, ok := (AqpErrorTranslator{}).ClassifyModelProbe(reply)
		if !ok || got.Fault != FaultModelDenied {
			t.Errorf("ClassifyModelProbe(%s) = %+v, %v, want model denied", body, got, ok)
		}
		if got, ok := (AqpErrorTranslator{}).TranslateError(reply); ok || got.Fault != FaultNone {
			t.Errorf("forward TranslateError changed for protocol entitlement: %+v, %v", got, ok)
		}
	}
}
