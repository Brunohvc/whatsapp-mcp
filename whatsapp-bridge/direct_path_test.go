package main

import (
	"testing"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"
)

// whatsmeow builds https://<host><directPath>&hash=..., so the direct path must keep the signed query
// (on 28/10/2026 every download_media got a 403 because the query was cut off).
func TestExtractDirectPathFromURLKeepsSignedQuery(t *testing.T) {
	url := "https://mmg.whatsapp.net/v/t62.7119-24/123_456_n.enc?ccb=11-4&oh=01_Q5A&oe=6544D6B3&_nc_sid=5e03e0&mms3=true"
	want := "/v/t62.7119-24/123_456_n.enc?ccb=11-4&oh=01_Q5A&oe=6544D6B3&_nc_sid=5e03e0&mms3=true"
	if got := extractDirectPathFromURL(url); got != want {
		t.Errorf("direct path sem a query assinada: %q", got)
	}
}

func TestExtractMediaInfoReturnsDirectPath(t *testing.T) {
	msg := &waProto.Message{DocumentMessage: &waProto.DocumentMessage{
		URL:        proto.String("https://mmg.whatsapp.net/v/t62.7119-24/1_n.enc?ccb=11-4&oh=a&oe=b&_nc_sid=c&mms3=true"),
		DirectPath: proto.String("/v/t62.7119-24/1_n.enc?ccb=11-4&oh=a&oe=b&_nc_sid=c"),
		FileName:   proto.String("nota.pdf"),
	}}
	_, _, _, directPath, _, _, _, _ := extractMediaInfo(msg)
	if directPath != "/v/t62.7119-24/1_n.enc?ccb=11-4&oh=a&oe=b&_nc_sid=c" {
		t.Errorf("direct path do proto perdida: %q", directPath)
	}
}
