package sms

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
)

// Bodies as the providers' SDKs and Symfony Notifier transports send them.
var providerBodies = []struct {
	name, gateway, body string
	auto                string // gateway detected on plain /sms, "" for the same
	want                SmsMessage
}{
	{name: "MessageBird, form of the Symfony transport", gateway: "messagebird",
		body: "originator=Shop&recipients%5B0%5D=%2B15551234567&body=Code+4821",
		want: SmsMessage{From: "Shop", To: "+15551234567", Message: "Code 4821"}},
	{name: "MessageBird, numbers in JSON", gateway: "messagebird",
		body: `{"originator":"Shop","recipients":[31612345678,31612345679],"body":"Code 4821"}`,
		want: SmsMessage{From: "Shop", To: "31612345678, 31612345679", Message: "Code 4821"}},
	{name: "MessageBird, one recipient as a plain form field", gateway: "messagebird",
		body: "recipients=31612345678&originator=YourName&body=This+is+a+test+message",
		want: SmsMessage{From: "YourName", To: "31612345678", Message: "This is a test message"}},
	{name: "Infobip v2", gateway: "infobip",
		body: `{"messages":[{"from":"Shop","destinations":[{"to":"+15551234567"},{"to":"+15551234568"}],"text":"Code 4821"}]}`,
		want: SmsMessage{From: "Shop", To: "+15551234567, +15551234568", Message: "Code 4821"}},
	{name: "Infobip v3", gateway: "infobip",
		body: `{"messages":[{"sender":"InfoSMS","destinations":[{"to":"41793026727"}],"content":{"text":"This is a sample message"}}]}`,
		want: SmsMessage{From: "InfoSMS", To: "41793026727", Message: "This is a sample message"}},
	{name: "Infobip, the sender is optional", gateway: "infobip",
		body: `{"messages":[{"destinations":[{"to":"41793026727"}],"text":"Hi"}]}`,
		want: SmsMessage{To: "41793026727", Message: "Hi"}},
	{name: "ClickSend", gateway: "clicksend",
		body: `{"messages":[{"source":"php","from":"Shop","to":"+61411111111","body":"Code 4821"}]}`,
		want: SmsMessage{From: "Shop", To: "+61411111111", Message: "Code 4821"}},
	{name: "ClickSend, the sender is optional", gateway: "clicksend",
		body: `{"messages":[{"to":"+61411111111","body":"Hi"}]}`,
		want: SmsMessage{To: "+61411111111", Message: "Hi"}},
	{name: "MessageMedia", gateway: "messagemedia",
		body: `{"messages":[{"source_number":"Shop","destination_number":"+15551234567","content":"Code 4821"}]}`,
		want: SmsMessage{From: "Shop", To: "+15551234567", Message: "Code 4821"}},
	{name: "GatewayAPI", gateway: "gatewayapi",
		body: `{"sender":"Shop","recipients":[{"msisdn":4512345678}],"message":"Code 4821"}`,
		want: SmsMessage{From: "Shop", To: "4512345678", Message: "Code 4821"}},
	{name: "smsmode", gateway: "smsmode",
		body: `{"body":{"text":"Code 4821"},"recipient":{"to":"+15551234567"},"from":"Shop"}`,
		want: SmsMessage{From: "Shop", To: "+15551234567", Message: "Code 4821"}},
	{name: "TurboSMS, documentation", gateway: "turbosms",
		body: `{"recipients":["380678998668"],"sms":{"sender":"TurboSMS","text":"Code 4821"}}`,
		want: SmsMessage{From: "TurboSMS", To: "380678998668", Message: "Code 4821"}},
	{name: "TurboSMS, form", gateway: "turbosms",
		body: "recipients[0]=380678998668&recipients[1]=380503288668&sms[sender]=TurboSMS&sms[text]=Hi",
		want: SmsMessage{From: "TurboSMS", To: "380678998668, 380503288668", Message: "Hi"}},
	{name: "TurboSMS, Symfony transport", gateway: "turbosms",
		body: `{"sms":{"sender":"Shop","recipients":["+15551234567"],"text":"Code 4821"}}`,
		want: SmsMessage{From: "Shop", To: "+15551234567", Message: "Code 4821"}},
	{name: "RingCentral", gateway: "ringcentral",
		body: `{"text":"Code 4821","from":{"phoneNumber":"+15550001111"},"to":[{"phoneNumber":"+15551234567"}]}`,
		want: SmsMessage{From: "+15550001111", To: "+15551234567", Message: "Code 4821"}},
	{name: "iqsms", gateway: "iqsms",
		body: `{"messages":[{"phone":"+79161234567","text":"Code 4821","sender":"Shop","clientId":"a1"}],"login":"l","password":"p"}`,
		want: SmsMessage{From: "Shop", To: "+79161234567", Message: "Code 4821"}},
	{name: "Mobyt", gateway: "mobyt",
		body: `{"message_type":"N","message":"Code 4821","recipient":["+15551234567"],"sender":"Shop"}`,
		want: SmsMessage{From: "Shop", To: "+15551234567", Message: "Code 4821"}},
	{name: "Clickatell", gateway: "clickatell",
		body: `{"from":"Shop","to":["+15551234567"],"text":"Code 4821"}`,
		want: SmsMessage{From: "Shop", To: "+15551234567", Message: "Code 4821"}},
	{name: "MessageMedia fields without its sender are generic", gateway: "generic",
		body: `{"destination_number":"+1555","message":"Hi","from":"Shop"}`,
		want: SmsMessage{From: "Shop", To: "+1555", Message: "Hi"}},
	{name: "flat MessageMedia", gateway: "messagemedia",
		body: `{"source_number":"Shop","destination_number":"+1555","content":"Hi"}`,
		want: SmsMessage{From: "Shop", To: "+1555", Message: "Hi"}},
	{name: "flat fields still work", gateway: "infobip", auto: "clickatell",
		body: `{"from":"Shop","to":"+15551234567","text":"Code 4821"}`,
		want: SmsMessage{From: "Shop", To: "+15551234567", Message: "Code 4821"}},
}

func handleBody(t *testing.T, path, body string) *event.Incoming {
	t.Helper()
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if strings.HasPrefix(body, "{") {
		r.Header.Set("Content-Type", "application/json")
	}
	inc, err := (&handler{}).Handle(r)
	if err != nil {
		t.Fatal(err)
	}
	if inc == nil {
		t.Fatalf("%s: nothing to store", path)
	}
	return inc
}

func decode(t *testing.T, inc *event.Incoming) SmsMessage {
	t.Helper()
	var msg SmsMessage
	if err := json.Unmarshal(inc.Payload, &msg); err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestHandler_ProviderBodies(t *testing.T) {
	for _, tt := range providerBodies {
		t.Run(tt.name, func(t *testing.T) {
			want := tt.want
			want.Gateway = tt.gateway
			// No warnings either: these are bodies the provider accepts.
			if got := decode(t, handleBody(t, "/sms/"+tt.gateway, tt.body)); !reflect.DeepEqual(got, want) {
				t.Errorf("/sms/%s:\n got %+v\nwant %+v", tt.gateway, got, want)
			}
			if tt.auto != "" {
				want.Gateway = tt.auto
			}
			if got := decode(t, handleBody(t, "/sms", tt.body)); !reflect.DeepEqual(got, want) {
				t.Errorf("/sms:\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestHandler_BatchIsOneEventPerMessage(t *testing.T) {
	body := `{"messages":[{"from":"Shop","to":"+111","body":"One"},{"from":"Shop","to":"+222"},{"from":"Shop","to":"+333","body":"Three"}]}`
	inc := handleBody(t, "/sms/clicksend/shop", body)
	all := append([]*event.Incoming{inc}, inc.More...)
	want := []SmsMessage{
		{From: "Shop", To: "+111", Message: "One", Gateway: "clicksend"},
		{From: "Shop", To: "+222", Gateway: "clicksend", Warnings: []string{"messages.body|body"}},
		{From: "Shop", To: "+333", Message: "Three", Gateway: "clicksend"},
	}
	if len(all) != len(want) {
		t.Fatalf("%d events, want %d", len(all), len(want))
	}
	for i, inc := range all {
		if got := decode(t, inc); !reflect.DeepEqual(got, want[i]) || inc.Project != "shop" {
			t.Errorf("event %d: %+v (project %q), want %+v", i, got, inc.Project, want[i])
		}
	}
}

func TestHandler_Batch(t *testing.T) {
	count := func(path, body string) int { return 1 + len(handleBody(t, path, body).More) }

	t.Run("detected once: an incomplete message is kept", func(t *testing.T) {
		if n := count("/sms", `{"messages":[{"to":"+111","body":"One"},{"to":"+222"}]}`); n != 2 {
			t.Errorf("%d events, want 2", n)
		}
	})
	t.Run("a provider without batches gets one event", func(t *testing.T) {
		if n := count("/sms/vonage", `{"api_key":"a","api_secret":"b","from":"a","to":"+1","text":"hi","messages":[{},{}]}`); n != 1 {
			t.Errorf("%d events, want 1", n)
		}
	})
	t.Run("only objects are messages", func(t *testing.T) {
		if n := count("/sms/clicksend", `{"messages":[1,2,{"to":"+111","body":"One"}]}`); n != 1 {
			t.Errorf("%d events, want 1", n)
		}
	})
	t.Run("capped", func(t *testing.T) {
		body := `{"messages":[{}` + strings.Repeat(",{}", 2*maxBatch) + `]}`
		if n := count("/sms/clicksend", body); n != maxBatch {
			t.Errorf("%d events, want %d", n, maxBatch)
		}
	})
	t.Run("the body is not copied per message", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`{"messages":[{}` + strings.Repeat(",{}", maxBatch-1) + "]")
		for i := range 8000 {
			fmt.Fprintf(&b, `,"k%d":1`, i)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(b.String()+"}"), &body); err != nil {
			t.Fatal(err)
		}
		gw := findByName("clicksend")
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				eachMessage(gw, body, func(map[string]any) {})
			}
		})
		if got := res.AllocedBytesPerOp(); got > 4<<20 {
			t.Errorf("%d bytes for one request", got)
		}
	})
}
