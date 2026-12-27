// Package gtfsjp holds the reviewed selection from Japan's GTFS Data Repository.
package gtfsjp

import "strings"

type coverage int

const (
	scheduleOnly coverage = iota
	paired
	pairedWithAlerts
)

// Use the directory's organization/feed pair, never the mutable display name,
// download URL or feed ID alone. The slug is Travigo's permanent ID suffix.
type selection struct {
	coverage                coverage
	publisher, slug, domain string
}

var reviewed = map[string]selection{
	"aketetsu/akechirailway":                  {scheduleOnly, "明知鉄道", "akechi-railway", "aketetsu.co.jp"},
	"asatetu/asakaigantetsudo":                {scheduleOnly, "阿佐海岸鉄道株式会社", "asa-coast-dmv", "asatetu.com"},
	"chitacity/chita-aiaibus":                 {pairedWithAlerts, "知多市", "chita", "city.chita.lg.jp"},
	"chitetsu/chitetsubus":                    {paired, "富山地方鉄道", "toyama-chitetsu-bus", "chitetsu.co.jp"},
	"chitetsu/chitetsushinaidensha":           {paired, "富山地方鉄道", "toyama-chitetsu-tram", "chitetsu.co.jp"},
	"hakubavalley/bus-hakubavalley-nagano-jp": {pairedWithAlerts, "HAKUBAVALLEY事務局", "hakuba-valley", "hakubavalley.com"},
	"hirosakicity/kounan-tetsudou":            {scheduleOnly, "弘前市", "konan-railway", "city.hirosaki.aomori.jp"},
	"imizucity/imizushi":                      {paired, "射水市", "imizu", "city.imizu.toyama.jp"},
	"isecity/communitybus":                    {pairedWithAlerts, "伊勢市", "ise-okage", "city.ise.mie.jp"},
	"isetetu/iserailway":                      {scheduleOnly, "伊勢鉄道", "ise-railway", "isetetu.co.jp"},
	"kaetsunou/kaetsunouippan":                {paired, "加越能バス", "kaetsuno-local", "kaetsunou.co.jp"},
	"kaetsunou/kaetsunousekaiisan":            {paired, "加越能バス", "kaetsuno-world-heritage", "kaetsunou.co.jp"},
	"kuma-bus/kuma-bus":                       {pairedWithAlerts, "熊本バス", "kumamoto-bus", "kuma-bus.co.jp"},
	"kumamoto-shiden/kumamotoshiden":          {scheduleOnly, "熊本市交通局", "kumamoto-tram", "kotsu-kumamoto.jp"},
	"kumamoto-toshibus/kumamoto-toshibus":     {pairedWithAlerts, "熊本都市バス", "kumamoto-city-bus", "kumamoto-toshibus.co.jp"},
	"kumamotodentetsu/kumamotodentetsu":       {scheduleOnly, "熊本電鉄", "kumamoto-dentetsu-rail", "kumamotodentetsu.co.jp"},
	"kumamotodentetsu/kumamotodentetsu-bus":   {pairedWithAlerts, "熊本電鉄", "kumamoto-dentetsu-bus", "kumamotodentetsu.co.jp"},
	"manyosen/manyosen":                       {paired, "万葉線", "manyosen", "manyosen.co.jp"},
	"mie-kotsu/sancochusei":                   {pairedWithAlerts, "三重交通", "mie-chusei", "sanco.co.jp"},
	"mie-kotsu/sancoiga":                      {pairedWithAlerts, "三重交通", "mie-iga", "sanco.co.jp"},
	"mie-kotsu/sancoinanki":                   {pairedWithAlerts, "三重交通", "mie-nanki", "sanco.co.jp"},
	"mie-kotsu/sancoise":                      {pairedWithAlerts, "三重交通", "mie-ise", "sanco.co.jp"},
	"mie-kotsu/sancokuwana":                   {pairedWithAlerts, "三重交通", "mie-kuwana", "sanco.co.jp"},
	"mie-kotsu/sancomatsusaka":                {pairedWithAlerts, "三重交通", "mie-matsusaka", "sanco.co.jp"},
	"mie-kotsu/sancoshima":                    {pairedWithAlerts, "三重交通", "mie-shima", "sanco.co.jp"},
	"mie-kotsu/sancoyokkaichi":                {pairedWithAlerts, "三重交通", "mie-yokkaichi", "sanco.co.jp"},
	"naganocity/shiei_noriaibus":              {pairedWithAlerts, "長野市", "nagano", "city.nagano.nagano.jp"},
	"namerikawacity/norumycar":                {paired, "滑川市", "namerikawa", "city.namerikawa.toyama.jp"},
	"nantocity/nanbus":                        {paired, "南砺市", "nanto", "city.nanto.toyama.jp"},
	"nyuzentown/noranmaicar":                  {paired, "入善町", "nyuzen", "town.nyuzen.toyama.jp"},
	"sankobus/sankobus":                       {pairedWithAlerts, "産交バス", "sanko-bus", "sankobus.jp"},
	"takaokacity/koueibus":                    {paired, "高岡市", "takaoka", "city.takaoka.toyama.jp"},
	"takeyakoutu/takeyakotsu":                 {pairedWithAlerts, "株式会社タケヤ交通", "takeya", "takeyakotsu.jp"},
	"tokonamecity/Gruun":                      {pairedWithAlerts, "常滑市", "tokoname", "city.tokoname.aichi.jp"},
	"toyamacity/maidohayabus":                 {paired, "富山市", "toyama-maidohaya", "city.toyama.toyama.jp"},
	"uozucity/junkai":                         {paired, "魚津市", "uozu", "city.uozu.toyama.jp"},
	"yamagatatetsudo/flowerliner":             {scheduleOnly, "山形鉄道株式会社", "yamagata-railway", "flower-liner.jp"},
}

// Regional portals serve multiple operators under one host. Compare the
// operators in agency.txt so a future directory listing triggers review.
var regionalOperators = map[string]string{
	// Hiroshima Bus Association
	"広島電鉄":      "hiroden.co.jp",
	"府中町":       "town.fuchu.hiroshima.jp",
	"広島交通":      "hiroko-group.co.jp",
	"広交観光":      "hiroko-group.co.jp",
	"備北交通":      "bihoku.co.jp",
	"ボンバス":      "bonbus.co.jp",
	"フォーブル":     "forble.jp",
	"ＪＲバス中国":    "chugoku-jrbus.co.jp",
	"ささき観光":     "sasakikanko.co.jp",
	"呉市":        "city.kure.lg.jp",
	"江田島バス":     "etajimabus.jp",
	"中国バス":      "chugokubus.jp",
	"鞆鉄道":       "tomotetsu.co.jp",
	"井笠バスカンパニー": "ikasabusco.jp",
	// Bus-Vision Okayama, Wakayama and Toki Liner
	"両備バス":        "ryobi-holdings.jp",
	"岡山電気軌道":      "okayama-kido.co.jp",
	"岡山電気軌道(バス)":  "okayama-kido.co.jp",
	"八晃運輸":        "megurin-okayama.com",
	"和歌山バス":       "wakayamabus.co.jp",
	"和歌山バス那賀":     "wakayamabusnaga.com",
	"新潟交通":        "niigata-kotsu.co.jp",
	"越後交通":        "echigo-kotsu.co.jp",
	"頸城自動車":       "marukei-g.com",
	"アイ・ケーアライアンス": "izumi-group.jp",
}

var normalizePublisher = strings.NewReplacer("株式会社", "", "有限会社", "", "(株)", "", "（株）", "", " ", "", "　", "")

func publisherKey(s string) string {
	return normalizePublisher.Replace(strings.TrimSpace(s))
}

func regionalMatch(name, domain string) bool {
	if _, ok := regionalOperators[name]; ok {
		return true
	}
	for _, site := range regionalOperators {
		if site == domain {
			return true
		}
	}
	return false
}

// A common publisher is a reason to review the service, not proof of duplication.
func HasPublisher(publisher, website string) bool {
	name, domain := publisherKey(publisher), host(website)
	for _, item := range reviewed {
		if name == publisherKey(item.publisher) || (domain != "" && domain == item.domain) {
			return true
		}
	}
	return regionalMatch(name, domain)
}
