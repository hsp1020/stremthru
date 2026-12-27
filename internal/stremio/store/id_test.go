package stremio_store

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIdParser(t *testing.T) {
	for _, tc := range []struct {
		name      string
		id        string
		idr       ParsedId
		storeCode string
	}{
		{"catalog rd", "st:store:rd", ParsedId{
			storeCode: "rd",
			storeName: "realdebrid",
		}, "rd"},
		{"catalog st-rd", "st:store:st-rd", ParsedId{
			isST:      true,
			storeCode: "rd",
			storeName: "realdebrid",
		}, "st-rd"},
		{"deprecated - catalog st", "st:store:st", ParsedId{
			isDeprecated: true,
			isST:         true,
		}, "st"},
		{"deprecated - catalog st:rd", "st:store:st:rd", ParsedId{
			isDeprecated: true,
			isST:         true,
			storeCode:    "rd",
			storeName:    "realdebrid",
		}, "st:rd"},
		{"meta rd", "st:store:rd:XXX", ParsedId{
			storeCode: "rd",
			storeName: "realdebrid",
		}, "rd"},
		{"meta st-rd", "st:store:st-rd:XXX", ParsedId{
			isST:      true,
			storeCode: "rd",
			storeName: "realdebrid",
		}, "st-rd"},
		{"deprecated - meta st", "st:store:st:XXX", ParsedId{
			isDeprecated: true,
			isST:         true,
		}, "st"},
		{"deprecated - meta st:rd", "st:store:st:rd:XXX", ParsedId{
			isDeprecated: true,
			isST:         true,
			storeCode:    "rd",
			storeName:    "realdebrid",
		}, "st:rd"},
		{"stream rd", "st:store:rd:XXX:scheme:%2F%2Fexample.com%2F000", ParsedId{
			storeCode: "rd",
			storeName: "realdebrid",
		}, "rd"},
		{"stream st-rd", "st:store:st-rd:XXX:scheme:%2F%2Fexample.com%2F000", ParsedId{
			isST:      true,
			storeCode: "rd",
			storeName: "realdebrid",
		}, "st-rd"},
		{"deprecated - stream st", "st:store:st:XXX:scheme:%2F%2Fexample.com%2F000", ParsedId{
			isDeprecated: true,
			isST:         true,
		}, "st"},
		{"deprecated - stream st:rd", "st:store:st:rd:XXX:scheme:%2F%2Fexample.com%2F000", ParsedId{
			isDeprecated: true,
			isST:         true,
			storeCode:    "rd",
			storeName:    "realdebrid",
		}, "st:rd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idr, err := parseId(tc.id)
			assert.Nil(t, err)
			assert.Equal(t, &tc.idr, idr)
			assert.Equal(t, tc.storeCode, idr.getStoreCode())
		})
	}
}

func TestPikPakOpaqueFileLinkAcrossCatalogs(t *testing.T) {
	const link = "stremthru://store/pikpak/aXRlbTpmaWxl"
	safe := encodePikPakFileLink(link)
	assert.NotContains(t, safe, "/")
	assert.NotContains(t, safe, "%")
	got, e := decodePikPakFileLink(safe)
	assert.NoError(t, e)
	assert.Equal(t, link, got)
	for _, code := range []string{"pp", "pp-webdl", "st-pp", "st-pp-webdl", "pp-folder-666f6c646572", "st-pp-folder-666f6c646572"} {
		id := getIdPrefix(code) + "item"
		idr, e := parseId(id)
		assert.NoError(t, e)
		for _, value := range []string{safe, url.PathEscape(link)} {
			item, file, _, e := getVideoIdAndData(id+":"+value, idr)
			assert.NoError(t, e)
			assert.Equal(t, "item", item)
			assert.Equal(t, link, file)
		}
	}
	_, e = decodePikPakFileLink(pikPakFileLinkMarker + "!")
	assert.Error(t, e)
	other, e := decodePikPakFileLink("https://example.test/file")
	assert.NoError(t, e)
	assert.Equal(t, "https://example.test/file", other)
}
