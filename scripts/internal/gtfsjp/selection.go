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
	"aketetsu/akechirailway":                    {scheduleOnly, "明知鉄道", "akechi-railway", "aketetsu.co.jp"},
	"asatetu/asakaigantetsudo":                  {scheduleOnly, "阿佐海岸鉄道株式会社", "asa-coast-dmv", "asatetu.com"},
	"awajicity/awaji-jenova-line-akashi-iwaya":  {scheduleOnly, "淡路市", "awaji-jenova", "city.awaji.lg.jp"},
	"chikuma-bus/rosenbus":                      {scheduleOnly, "千曲バス株式会社", "chikuma", "chikuma-bus.com"},
	"chitabus/chitabus":                         {scheduleOnly, "知多乗合（知多バス）", "chita-bus", "chitabus.co.jp"},
	"chitacity/chita-aiaibus":                   {pairedWithAlerts, "知多市", "chita", "city.chita.lg.jp"},
	"chitetsu/chitetsubus":                      {paired, "富山地方鉄道", "toyama-chitetsu-bus", "chitetsu.co.jp"},
	"chitetsu/chitetsushinaidensha":             {paired, "富山地方鉄道", "toyama-chitetsu-tram", "chitetsu.co.jp"},
	"hakubavalley/bus-hakubavalley-nagano-jp":   {pairedWithAlerts, "HAKUBAVALLEY事務局", "hakuba-valley", "hakubavalley.com"},
	"hirosakicity/kounan-tetsudou":              {scheduleOnly, "弘前市", "konan-railway", "city.hirosaki.aomori.jp"},
	"imizucity/imizushi":                        {paired, "射水市", "imizu", "city.imizu.toyama.jp"},
	"isecity/communitybus":                      {pairedWithAlerts, "伊勢市", "ise-okage", "city.ise.mie.jp"},
	"isetetu/iserailway":                        {scheduleOnly, "伊勢鉄道", "ise-railway", "isetetu.co.jp"},
	"jr-east-morioka/JR-east_tsugaruline":       {scheduleOnly, "JR東日本盛岡支社", "jr-east-tsugaru-bus", "traininfo.jreast.co.jp"},
	"jr-east-morioka/JReast_wandotaxi":          {scheduleOnly, "JR東日本盛岡支社", "jr-east-wan-taxi", "traininfo.jreast.co.jp"},
	"kaetsunou/kaetsunouippan":                  {paired, "加越能バス", "kaetsuno-local", "kaetsunou.co.jp"},
	"kaetsunou/kaetsunousekaiisan":              {paired, "加越能バス", "kaetsuno-world-heritage", "kaetsunou.co.jp"},
	"kochi-ekimae-kanko/GTFS-Ekimae_Expressbus": {scheduleOnly, "株式会社高知駅前観光", "kochi-ekimae-express", "kochiekimaekanko.jp"},
	"kotosan/marugame-community":                {scheduleOnly, "琴参バス株式会社", "kotosan-marugame", "kotosan.co.jp"},
	"kotosan/sakaide-local":                     {scheduleOnly, "琴参バス株式会社", "kotosan-sakaide", "kotosan.co.jp"},
	"kuma-bus/kuma-bus":                         {pairedWithAlerts, "熊本バス", "kumamoto-bus", "kuma-bus.co.jp"},
	"kumamoto-shiden/kumamotoshiden":            {scheduleOnly, "熊本市交通局", "kumamoto-tram", "kotsu-kumamoto.jp"},
	"kumamoto-toshibus/kumamoto-toshibus":       {pairedWithAlerts, "熊本都市バス", "kumamoto-city-bus", "kumamoto-toshibus.co.jp"},
	"kumamotodentetsu/kumamotodentetsu":         {scheduleOnly, "熊本電鉄", "kumamoto-dentetsu-rail", "kumamotodentetsu.co.jp"},
	"kumamotodentetsu/kumamotodentetsu-bus":     {pairedWithAlerts, "熊本電鉄", "kumamoto-dentetsu-bus", "kumamotodentetsu.co.jp"},
	"kumanogobobus/kumanogobobus_gobo":          {scheduleOnly, "熊野御坊南海バス株式会社", "kumano-gobo-gobo", "kumanogobobus.nankai-nanki.jp"},
	"kumanogobobus/kumanogobobus_kumano":        {scheduleOnly, "熊野御坊南海バス株式会社", "kumano-gobo-kumano", "kumanogobobus.nankai-nanki.jp"},
	"kusakarukotsu/kusakarubus":                 {scheduleOnly, "草軽交通株式会社", "kusakaru", "kkkg.co.jp"},
	"manyosen/manyosen":                         {paired, "万葉線", "manyosen", "manyosen.co.jp"},
	"meikaijo/ship":                             {scheduleOnly, "名鉄海上観光船株式会社", "meitetsu-marine", "meikaijo.co.jp"},
	"meikobus/meikobus":                         {scheduleOnly, "明光バス株式会社", "meiko", "meikobus.jp"},
	"mie-kotsu/sancochusei":                     {pairedWithAlerts, "三重交通", "mie-chusei", "sanco.co.jp"},
	"mie-kotsu/sancoiga":                        {pairedWithAlerts, "三重交通", "mie-iga", "sanco.co.jp"},
	"mie-kotsu/sancoinanki":                     {pairedWithAlerts, "三重交通", "mie-nanki", "sanco.co.jp"},
	"mie-kotsu/sancoise":                        {pairedWithAlerts, "三重交通", "mie-ise", "sanco.co.jp"},
	"mie-kotsu/sancokuwana":                     {pairedWithAlerts, "三重交通", "mie-kuwana", "sanco.co.jp"},
	"mie-kotsu/sancomatsusaka":                  {pairedWithAlerts, "三重交通", "mie-matsusaka", "sanco.co.jp"},
	"mie-kotsu/sancoshima":                      {pairedWithAlerts, "三重交通", "mie-shima", "sanco.co.jp"},
	"mie-kotsu/sancoyokkaichi":                  {pairedWithAlerts, "三重交通", "mie-yokkaichi", "sanco.co.jp"},
	"munakatacity/MunakataCityJinoshimaFerry":   {scheduleOnly, "宗像市", "munakata-jinoshima-ferry", "city.munakata.lg.jp"},
	"munakatacity/MunakataCityOshimaFerry":      {scheduleOnly, "宗像市", "munakata-oshima-ferry", "city.munakata.lg.jp"},
	"nagadenbus/nagadenbus-exp":                 {scheduleOnly, "長電バス株式会社", "nagaden-express", "nagadenbus.co.jp"},
	"nagadenbus/nagadenbus-iizuna":              {scheduleOnly, "長電バス株式会社", "nagaden-iizuna", "nagadenbus.co.jp"},
	"nagadenbus/nagadenbus-nagano":              {scheduleOnly, "長電バス株式会社", "nagaden-nagano", "nagadenbus.co.jp"},
	"nagadenbus/nagadenbus-nakano":              {scheduleOnly, "長電バス株式会社", "nagaden-nakano", "nagadenbus.co.jp"},
	"naganocity/shiei_noriaibus":                {pairedWithAlerts, "長野市", "nagano", "city.nagano.nagano.jp"},
	"namerikawacity/norumycar":                  {paired, "滑川市", "namerikawa", "city.namerikawa.toyama.jp"},
	"nantocity/nanbus":                          {paired, "南砺市", "nanto", "city.nanto.toyama.jp"},
	"narutocity/narutocitytosen":                {scheduleOnly, "鳴門市", "naruto-ferry", "city.naruto.tokushima.jp"},
	"nemurokotsu/nemurobus":                     {scheduleOnly, "根室交通株式会社", "nemuro-bus", "nemurokotsu.com"},
	"nishiocity/tosen":                          {scheduleOnly, "西尾市", "sakushima-ferry", "city.nishio.aichi.jp"},
	"nouhibus/nouhibus":                         {scheduleOnly, "濃飛乗合自動車（濃飛バス）", "nohi", "nouhibus.co.jp"},
	"nouhibus/takayama_shuyu":                   {scheduleOnly, "濃飛乗合自動車（濃飛バス）", "takayama-loop", "nouhibus.co.jp"},
	"nyuzentown/noranmaicar":                    {paired, "入善町", "nyuzen", "town.nyuzen.toyama.jp"},
	"rinkan/hashimoto-rinkandenentoshi":         {scheduleOnly, "南海りんかんバス株式会社", "rinkan-hashimoto", "rinkan.co.jp"},
	"rinkan/koyasan":                            {scheduleOnly, "南海りんかんバス株式会社", "rinkan-koyasan", "rinkan.co.jp"},
	"ryujinbus/ryujinbus":                       {scheduleOnly, "龍神自動車株式会社", "ryujin", "ryujinbus.com"},
	"sankobus/sankobus":                         {pairedWithAlerts, "産交バス", "sanko-bus", "sankobus.jp"},
	"seisan-kanko/seisankanko_limousine":        {scheduleOnly, "西讃観光", "takamatsu-airport-bus", "k-sss.com"},
	"shimacity/agowanteikisen":                  {scheduleOnly, "志摩市", "ago-bay-ferry", "city.shima.mie.jp"},
	"shimoko/shimokitakotsu":                    {scheduleOnly, "下北交通株式会社", "shimokita", "shimoko.jp"},
	"shingutown/TownFerryShingu":                {scheduleOnly, "新宮町", "shingu-ferry", "town.shingu.fukuoka.jp"},
	"shonaikotsu/SHONAIKOTSU":                   {scheduleOnly, "庄内交通", "shonai", "shonaikotsu.jp"},
	"takaokacity/koueibus":                      {paired, "高岡市", "takaoka", "city.takaoka.toyama.jp"},
	"takeyakoutu/takeyakotsu":                   {pairedWithAlerts, "株式会社タケヤ交通", "takeya", "takeyakotsu.jp"},
	"tobacity/teikisen":                         {scheduleOnly, "鳥羽市", "toba-ferry", "city.toba.mie.jp"},
	"tohtetsu/tohtetsu_ena":                     {scheduleOnly, "東濃鉄道", "tohtetsu-ena", "tohtetsu.co.jp"},
	"tohtetsu/tohtetsu_kani":                    {scheduleOnly, "東濃鉄道", "tohtetsu-kani", "tohtetsu.co.jp"},
	"tohtetsu/tohtetsu_tajimi":                  {scheduleOnly, "東濃鉄道", "tohtetsu-tajimi", "tohtetsu.co.jp"},
	"tokonamecity/Gruun":                        {pairedWithAlerts, "常滑市", "tokoname", "city.tokoname.aichi.jp"},
	"tokubus/tokushimabus":                      {scheduleOnly, "徳島バス株式会社", "tokushima-bus", "tokubus.co.jp"},
	"tokushima-shiei/tokushimacitybus":          {scheduleOnly, "徳島市交通局", "tokushima-city-bus", "city.tokushima.tokushima.jp"},
	"towadakankodentetsu/toutetsu":              {scheduleOnly, "十和田観光電鉄株式会社", "towada", "toutetsu.co.jp"},
	"toyamacity/maidohayabus":                   {paired, "富山市", "toyama-maidohaya", "city.toyama.toyama.jp"},
	"tsu-airportline/airportline":               {scheduleOnly, "津エアポートライン", "tsu-airport-line", "tsu-airportline.co.jp"},
	"uedabus/noriai_bus":                        {scheduleOnly, "上田バス株式会社", "ueda", "uedabus.co.jp"},
	"ugokotsu/ugokotsu_honjo":                   {scheduleOnly, "羽後交通株式会社", "ugo-honjo", "ugokotsu.co.jp"},
	"ugokotsu/ugokotsu_tazawako":                {scheduleOnly, "羽後交通株式会社", "ugo-tazawako", "ugokotsu.co.jp"},
	"uozucity/junkai":                           {paired, "魚津市", "uozu", "city.uozu.toyama.jp"},
	"yamagatatetsudo/flowerliner":               {scheduleOnly, "山形鉄道株式会社", "yamagata-railway", "flower-liner.jp"},
	"yamakobus/YAMAKOBUS":                       {scheduleOnly, "山形交通", "yamako", "yamakobus.jp"},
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
	// Bus-Vision Toyohashi, Okayama, Wakayama and Toki Liner
	"豊鉄バス":        "toyotetsu.jp",
	"豊橋鉄道":        "toyotetsu.com",
	"豊橋市":         "city.toyohashi.lg.jp",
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
