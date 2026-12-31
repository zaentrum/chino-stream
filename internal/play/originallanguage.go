package play

import (
	"regexp"

	"github.com/zaentrum/chino-stream/internal/pkgmanifest"
)

// The audio tracks in a title's original language, the one it was made in
// (katalog-api's originalLanguage of the item): /play/info marks each with
// "original". The catalog's word alone decides it: a source's own "original"
// flag, which releases rarely set, is not read.

// markOriginal sets "original": true on the plain tracks of /play/info's
// audio_tracks that are in the language original, every one of them; where
// none of that language is plain, on its commentaries and described tracks
// (their "commentary" and "described"). A title whose original language
// is not known, or names none (und; zxx, without dialogue), marks nothing,
// and so does a track of no known language.
func markOriginal(tracks []map[string]any, original string) {
	made := spokenLanguage(original)
	var plain, aside []map[string]any
	for _, t := range tracks {
		isAside := t["commentary"] == true || t["described"] == true
		if language, _ := t["language"].(string); made == "" || spokenLanguage(language) != made {
			continue
		}
		if isAside {
			aside = append(aside, t)
		} else {
			plain = append(plain, t)
		}
	}
	if len(plain) == 0 {
		plain = aside
	}
	for _, t := range plain {
		t["original"] = true
	}
}

// renditionKind reports whether a package's audio rendition is a commentary
// and whether it is an audio description: by what the package keeps of the
// file's flags (a record's purpose, a manifest's commentary and
// visualImpaired), else by its source's title or its name (kindByName).
func renditionKind(a pkgmanifest.AudioRendition) (commentary, described bool) {
	titleCommentary, titleDescribed := kindByName(a.Title)
	nameCommentary, nameDescribed := kindByName(a.Name)
	return a.Commentary || a.Purpose == "commentary" || titleCommentary || nameCommentary,
		a.VisualImpaired || a.Purpose == "description" || titleDescribed || nameDescribed
}

// kindByName reports whether a track's name says it is a commentary, and
// whether it says it is an audio description, as the packager reads a title
// (libv2_records' audio_purpose): "No commentary" is no commentary.
func kindByName(name string) (commentary, described bool) {
	return commentaryWords.MatchString(noCommentary.ReplaceAllString(name, " ")), descriptionWords.MatchString(name)
}

const commentaryWord = `(?:commentary|kommentar|commentaire|comentario|commento|commentaar)`

var (
	commentaryWords  = regexp.MustCompile(`(?i)` + commentaryWord)
	descriptionWords = regexp.MustCompile(`(?i)audio description|descriptive (video|audio)|audiodeskription|audiodescription`)
	// noCommentary is a commentary word taken back: right after a negation,
	// or past articles and possessives alone ("without the director's
	// commentary"), or a word that says it itself ("Kommentarlos").
	noCommentary = regexp.MustCompile(`(?i)\b(?:no|without|w/o|ohne|keine?[nrs]?|sans|sin|senza|zonder|geen)[\s\-:]+` +
		`(?:(?:the|any|a|an|audio|director(?:'|’)?s|des|del|di|van|de|der|die|das|le|la|el)[\s\-]+){0,3}` +
		`(?:` + commentaryWord + `|comments?)|\bnon[\s\-]?` + commentaryWord +
		`|kommentar[\s\-]?(?:los|frei)|commentary[\s\-]?free`)
)

// spokenLanguage is a track's or a title's language code in one spelling, to
// compare two by: the ISO 639-2/T code of its primary subtag, for an ISO
// 639-1, 639-2/T or 639-2/B code ("de", "deu", "ger", "de-CH" are "deu").
// Mandarin (cmn) counts as Chinese, Filipino (fil) as Tagalog, and both forms
// of Norwegian (nob, nno) as Norwegian; Cantonese (yue) stays its own, so a
// Cantonese title's Mandarin dub is never taken for it. "" for no code, and
// for one that names no language (und, zxx, mul, mis).
func spokenLanguage(code string) string {
	p := primarySubtag(code)
	if len(p) == 2 {
		p = iso6392Of[p]
	}
	if t, ok := iso6392Alias[p]; ok {
		p = t
	}
	switch p {
	case "und", "zxx", "mul", "mis":
		return ""
	}
	if len(p) != 3 {
		return ""
	}
	return p
}

// iso6392Alias are the codes that name a language another code names: the ISO
// 639-2/B codes that differ from their terminology form, the withdrawn codes
// of Croatian and Serbian, and the single languages counted as above.
var iso6392Alias = map[string]string{
	"alb": "sqi", "arm": "hye", "baq": "eus", "bur": "mya", "chi": "zho", "cze": "ces", "dut": "nld",
	"fre": "fra", "geo": "kat", "ger": "deu", "gre": "ell", "ice": "isl", "mac": "mkd", "mao": "mri",
	"may": "msa", "per": "fas", "rum": "ron", "slo": "slk", "tib": "bod", "wel": "cym",
	"scr": "hrv", "scc": "srp",
	"cmn": "zho", "fil": "tgl", "nob": "nor", "nno": "nor",
}

// iso6392Of is the ISO 639-2/T code of every ISO 639-1 code, the withdrawn
// ones still found in files as the codes that replaced them.
var iso6392Of = map[string]string{
	"aa": "aar", "ab": "abk", "ae": "ave", "af": "afr", "ak": "aka", "am": "amh", "an": "arg", "ar": "ara",
	"as": "asm", "av": "ava", "ay": "aym", "az": "aze",
	"ba": "bak", "be": "bel", "bg": "bul", "bh": "bih", "bi": "bis", "bm": "bam", "bn": "ben", "bo": "bod",
	"br": "bre", "bs": "bos",
	"ca": "cat", "ce": "che", "ch": "cha", "co": "cos", "cr": "cre", "cs": "ces", "cu": "chu", "cv": "chv",
	"cy": "cym",
	"da": "dan", "de": "deu", "dv": "div", "dz": "dzo",
	"ee": "ewe", "el": "ell", "en": "eng", "eo": "epo", "es": "spa", "et": "est", "eu": "eus",
	"fa": "fas", "ff": "ful", "fi": "fin", "fj": "fij", "fo": "fao", "fr": "fra", "fy": "fry",
	"ga": "gle", "gd": "gla", "gl": "glg", "gn": "grn", "gu": "guj", "gv": "glv",
	"ha": "hau", "he": "heb", "hi": "hin", "ho": "hmo", "hr": "hrv", "ht": "hat", "hu": "hun", "hy": "hye",
	"hz": "her",
	"ia": "ina", "id": "ind", "ie": "ile", "ig": "ibo", "ii": "iii", "ik": "ipk", "io": "ido", "is": "isl",
	"it": "ita", "iu": "iku",
	"ja": "jpn", "jv": "jav",
	"ka": "kat", "kg": "kon", "ki": "kik", "kj": "kua", "kk": "kaz", "kl": "kal", "km": "khm", "kn": "kan",
	"ko": "kor", "kr": "kau", "ks": "kas", "ku": "kur", "kv": "kom", "kw": "cor", "ky": "kir",
	"la": "lat", "lb": "ltz", "lg": "lug", "li": "lim", "ln": "lin", "lo": "lao", "lt": "lit", "lu": "lub",
	"lv": "lav",
	"mg": "mlg", "mh": "mah", "mi": "mri", "mk": "mkd", "ml": "mal", "mn": "mon", "mr": "mar", "ms": "msa",
	"mt": "mlt", "my": "mya",
	"na": "nau", "nb": "nob", "nd": "nde", "ne": "nep", "ng": "ndo", "nl": "nld", "nn": "nno", "no": "nor",
	"nr": "nbl", "nv": "nav", "ny": "nya",
	"oc": "oci", "oj": "oji", "om": "orm", "or": "ori", "os": "oss",
	"pa": "pan", "pi": "pli", "pl": "pol", "ps": "pus", "pt": "por",
	"qu": "que",
	"rm": "roh", "rn": "run", "ro": "ron", "ru": "rus", "rw": "kin",
	"sa": "san", "sc": "srd", "sd": "snd", "se": "sme", "sg": "sag", "si": "sin", "sk": "slk", "sl": "slv",
	"sm": "smo", "sn": "sna", "so": "som", "sq": "sqi", "sr": "srp", "ss": "ssw", "st": "sot", "su": "sun",
	"sv": "swe", "sw": "swa",
	"ta": "tam", "te": "tel", "tg": "tgk", "th": "tha", "ti": "tir", "tk": "tuk", "tl": "tgl", "tn": "tsn",
	"to": "ton", "tr": "tur", "ts": "tso", "tt": "tat", "tw": "twi", "ty": "tah",
	"ug": "uig", "uk": "ukr", "ur": "urd", "uz": "uzb",
	"ve": "ven", "vi": "vie", "vo": "vol",
	"wa": "wln", "wo": "wol",
	"xh": "xho",
	"yi": "yid", "yo": "yor",
	"za": "zha", "zh": "zho", "zu": "zul",
	// withdrawn, and still in files
	"iw": "heb", "in": "ind", "ji": "yid", "jw": "jav", "mo": "ron",
}
