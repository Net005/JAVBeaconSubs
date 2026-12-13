package engine

import (
	"encoding/json"
	"testing"
)

func TestCohereSegmentsSplitOnGapAndLength(t *testing.T) {
	raw := `{"transcription":[{"offsets":{"from":0,"to":9920},"text":"x","words":[
	{"text":"こ","offsets":{"from":0,"to":160}},{"text":"ん","offsets":{"from":160,"to":230}},
	{"text":"に","offsets":{"from":230,"to":400}},{"text":"今","offsets":{"from":1600,"to":1840}},
	{"text":"日","offsets":{"from":1840,"to":1920}}]}]}`
	var doc cohereDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	got := cohereSegments(doc)
	if len(got) != 2 || got[0].Text != "こんに" || got[0].EndMS != 400 || got[1].Text != "今日" || got[1].StartMS != 1600 {
		t.Fatalf("unexpected segments: %+v", got)
	}
}

func TestCohereSegmentsWithoutWordsUsesSegment(t *testing.T) {
	var doc cohereDocument
	_ = json.Unmarshal([]byte(`{"transcription":[{"offsets":{"from":100,"to":900},"text":" はい "}]}`), &doc)
	got := cohereSegments(doc)
	if len(got) != 1 || got[0].Text != "はい" || got[0].StartMS != 100 {
		t.Fatalf("unexpected segments: %+v", got)
	}
}

func TestPrimaryASRIdentityFollowsBackend(t *testing.T) {
	r := &Runner{}
	r.cfg.Whisper.QwenModel = "Qwen/Qwen3-ASR-1.7B"
	r.cfg.Whisper.CohereModel = "/models/cohere-transcribe-2-q8_0.gguf"
	r.cfg.Whisper.Backend = "cohere"
	if got := r.primaryASRIdentity(); got != "cohere-transcribe-2:cohere-transcribe-2-q8_0.gguf" {
		t.Fatalf("cohere identity: %q", got)
	}
	r.cfg.Whisper.Backend = "qwen"
	if got := r.primaryASRIdentity(); got == "" || got[:4] != "Qwen" {
		t.Fatalf("qwen identity: %q", got)
	}
}
