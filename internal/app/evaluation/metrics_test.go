package evaluation

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/imalimin/mass/internal/app/identity"
)

func TestAggregateIncludesRetriesAndDeduplicatesSteps(t *testing.T) {
	raw := []string{
		`{"seq":1,"type":"run_accepted","run_id":"a","accepted_at":"2026-11-19T00:00:00Z"}`,
		`{"seq":2,"type":"model_step","run_id":"a","step":1,"model":{"usage":{"input_tokens":10,"input_cached_tokens":4,"output_tokens":5,"reasoning_tokens":2}}}`,
		`{"seq":3,"type":"model_step","run_id":"a","step":1,"retry_of":"first","model":{"usage":{"input_tokens":20,"output_tokens":8,"reasoning_tokens":3}}}`,
		`{"seq":4,"type":"model_step","run_id":"a","step":2,"purpose":"summary","model":{"usage":null}}`,
		`{"seq":5,"type":"run_finished","run_id":"a","finished_at":"2026-11-19T00:00:01Z"}`,
		`{"seq":6,"type":"run_accepted","run_id":"b","accepted_at":"2026-11-19T00:00:02Z"}`,
		`{"seq":7,"type":"model_step","run_id":"b","step":1,"model":{"usage":{"input_tokens":30,"output_tokens":9}}}`,
		`{"seq":8,"type":"run_finished","run_id":"b","finished_at":"2026-11-19T00:00:04Z"}`,
		`{"seq":9,"type":"model_step","run_id":"other","step":1,"model":{"usage":{"input_tokens":999}}}`,
	}
	records := []json.RawMessage{}
	for _, r := range raw {
		records = append(records, json.RawMessage(r))
	}
	records = append(records, records[1])
	m, err := Aggregate(records, []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if *m.InputTokens != 60 || *m.InputCachedTokens != 4 || *m.OutputTokens != 22 || *m.ReasoningTokens != 5 || *m.StepCount != 3 || *m.DurationMS != 4000 {
		t.Fatalf("wrong aggregate: %+v", m)
	}
	zero, err := Aggregate(nil, nil)
	if err != nil || *zero.InputTokens != 0 || *zero.StepCount != 0 || zero.DurationMS != nil {
		t.Fatalf("wrong empty metrics: %+v %v", zero, err)
	}
}
func TestDatasetValidation(t *testing.T) {
	text := func(value string) Turn { return Turn{Content: []Part{{Type: "text", Text: value}}} }
	img := func(rawURL string) Part { return Part{Type: "image_url", ImageURL: &URL{URL: rawURL}} }
	spaceA := "aaaaaaaaaaaaaaaa"
	spaceB := "bbbbbbbbbbbbbbbb"
	spaceAImg := "/api/v1/spaces/" + spaceA + "/evaluation/images/11111111-2222-3333-4444-555555555555.png"
	spaceBImg := "/api/v1/spaces/" + spaceB + "/evaluation/images/11111111-2222-3333-4444-555555555555.png"

	valid := DatasetInput{Name: "测试", Cases: []Case{
		{Turns: []Turn{
			text("  原文\n"),
			{Content: []Part{{Type: "text", Text: "看图回答"}, img(spaceAImg)}},
			{Content: []Part{img(spaceAImg)}},
		}},
	}}
	if err := ValidateDatasetForSpace(spaceA, valid); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDatasetForSpace(spaceB, valid); !errors.Is(err, identity.ErrInvalid) {
		t.Fatalf("cross-space evaluation image accepted: %v", err)
	}

	video := DatasetInput{Name: "媒体", Cases: []Case{{Turns: []Turn{text("first"), {Content: []Part{{Type: "video_url", VideoURL: &URL{URL: "https://example.test/v.mp4"}}}}}}}}
	if err := ValidateDataset(video); !errors.Is(err, identity.ErrCapability) {
		t.Fatalf("video_url accepted or wrong error: %v", err)
	}

	tooMany := make([]Part, 0, 9)
	for range 9 {
		tooMany = append(tooMany, img(spaceAImg))
	}
	for _, badImg := range []DatasetInput{
		{Name: "bad1", Cases: []Case{{Turns: []Turn{{Content: []Part{{Type: "image_url"}}}}}}},
		{Name: "bad2", Cases: []Case{{Turns: []Turn{{Content: []Part{img("data:image/png;base64,abc")}}}}}},
		{Name: "bad3", Cases: []Case{{Turns: []Turn{{Content: []Part{img("file:///etc/passwd")}}}}}},
		{Name: "bad4", Cases: []Case{{Turns: []Turn{{Content: []Part{img(spaceBImg)}}}}}},
		{Name: "bad5", Cases: []Case{{Turns: []Turn{{Content: tooMany}}}}},
		{Name: "bad_external_https", Cases: []Case{{Turns: []Turn{{Content: []Part{img("https://example.test/a.png")}}}}}},
		{Name: "bad_metadata_ssrf", Cases: []Case{{Turns: []Turn{{Content: []Part{img("http://169.254.169.254/latest/meta-data/")}}}}}},
		{Name: "bad_loopback_ssrf", Cases: []Case{{Turns: []Turn{{Content: []Part{img("http://127.0.0.1:8080/internal.png")}}}}}},
	} {
		if err := ValidateDatasetForSpace(spaceA, badImg); !errors.Is(err, identity.ErrInvalid) {
			t.Fatalf("invalid image dataset accepted: %s -> %v", badImg.Name, err)
		}
	}

	if err := ValidateDataset(DatasetInput{Name: "空集", Cases: []Case{}}); err != nil {
		t.Fatal(err)
	}
	for _, in := range []DatasetInput{{Name: "x", Cases: nil}, {Name: "x", Cases: []Case{{Turns: nil}}}, {Name: "x", Cases: []Case{{Turns: []Turn{text(" ")}}}}} {
		if ValidateDataset(in) == nil {
			t.Fatalf("invalid dataset accepted: %+v", in)
		}
	}
}
