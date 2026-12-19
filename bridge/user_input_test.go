package bridge

import (
	"encoding/json"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

func sampleUserInput(t *testing.T) codexUserInputParams {
	t.Helper()
	var p codexUserInputParams
	raw := `{"threadId":"th-1","turnId":"tu-1","itemId":"it-1","isBlocking":false,"autoResolutionMs":30000,"questions":[
	 {"id":"color","header":"颜色","question":"喜欢哪种颜色？","isOther":true,"isSecret":false,"options":[{"label":"红","description":""},{"label":"蓝","description":"冷色"}]},
	 {"id":"name","header":"","question":"你叫什么？","isOther":false,"isSecret":false,"options":null}
	]}`
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUserInputElicitationCarriesQuestionsAndTimeLimit(t *testing.T) {
	params, err := userInputElicitation("th-1", sampleUserInput(t))
	if err != nil {
		t.Fatal(err)
	}
	if params.Mode != "form" || params.Message != "2 questions" || params.SessionID != "th-1" {
		t.Fatalf("params = %+v", params)
	}
	if params.Meta["vantaloom/timeoutSeconds"] != int64(30) {
		t.Fatalf("timeout = %v", params.Meta["vantaloom/timeoutSeconds"])
	}
	b, _ := json.Marshal(params.Meta["vantaloom/questions"])
	var qs []struct {
		ID          string `json:"id"`
		AllowCustom bool   `json:"allowCustom"`
		Options     []any  `json:"options"`
	}
	if err := json.Unmarshal(b, &qs); err != nil {
		t.Fatal(err)
	}
	if len(qs) != 2 || qs[0].ID != "color" || !qs[0].AllowCustom || len(qs[0].Options) != 2 || !qs[1].AllowCustom {
		t.Fatalf("questions = %s", b)
	}
}

func TestUserInputResponseMapsAnswersAndSkips(t *testing.T) {
	content := `{"answers":[{"id":"color","selected":["蓝"]},{"id":"name","selected":[],"custom":"小明"}]}`
	got, _ := json.Marshal(userInputResponse(acp.ElicitationCreateResult{Action: "accept", Content: json.RawMessage(content)}))
	if string(got) != `{"answers":{"color":{"answers":["蓝"]},"name":{"answers":["小明"]}}}` {
		t.Fatalf("accept = %s", got)
	}
	got, _ = json.Marshal(userInputResponse(acp.ElicitationCreateResult{Action: "decline"}))
	if string(got) != `{"answers":{}}` {
		t.Fatalf("decline = %s", got)
	}
}
