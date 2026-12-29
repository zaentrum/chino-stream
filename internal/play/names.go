package play

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// What a track is called - the NAME of an on-the-fly audio rendition and the
// name /play/info gives a track - by the rule the packager names its
// renditions with (packager.py _track_display_name) and the clients label
// tracks with (chino-web's lib/languages.ts): the name of the track's
// language, with the script and the region its tag or its title names in
// brackets ("Portuguese (Brazil)", langtags.go), then what its source title
// says besides ("English · Commentary"). A track in no known language is
// called what its title says, else "Unknown"; "zxx" is "No dialogue". The
// source's title as it is is no name: it is free text, often the source's
// codec ("AC3 5.1 @ 640 Kbps"), wrong anyway once the track is stereo AAC.

// audioRenditionNames are the NAMEs of the master's audio renditions, in
// track order: each track's audioRenditionName, unique in the group as RFC
// 8216 wants them.
func audioRenditionNames(tracks []TrackInfo) []string {
	names := make([]string, len(tracks))
	for i, t := range tracks {
		names[i] = audioRenditionName(t)
	}
	return uniqueNames(names)
}

// audioRenditionName is what a player lists an on-the-fly audio rendition
// as: trackDisplayName of its language and title.
func audioRenditionName(t TrackInfo) string {
	return trackDisplayName(t.Language, t.Title)
}

// uniqueNames are names, a second and later one that reads the same
// numbered: a second "English" is "English (2)".
func uniqueNames(names []string) []string {
	out := make([]string, len(names))
	used := make(map[string]bool, len(names))
	for i, base := range names {
		name := base
		for n := 2; used[name]; n++ {
			name = fmt.Sprintf("%s (%d)", base, n)
		}
		used[name] = true
		out[i] = name
	}
	return out
}

// trackDisplayName is a track's name: the name of its language, with the
// script and the region its tag or its title names ("Portuguese (Brazil)"
// for "PT-BR" on "por"), then what its title says besides ("English ·
// Commentary"); a track in no known language what its title says, else
// "Unknown"; one without dialogue "No dialogue".
func trackDisplayName(language, title string) string {
	said := readTitle(title, language)
	if p := primarySubtag(language); (p == "" || p == "und") && said.words != "" {
		return said.words
	}
	if said.words != "" {
		return langDisplay(said.tag(language)) + " · " + said.words
	}
	return langDisplay(said.tag(language))
}

// trackTag is the language /play/info tags a track with: its own code, with
// the script and the region its title names where the code names none -
// "pt-BR" for a "por" track titled "PT-BR" or "Português (BR)", "zh-Hans"
// for a "chi" one titled "简体中文" - as its name says them (trackDisplayName).
func trackTag(language, title string) string {
	return toldCode(readTitle(title, language).tag(language))
}

// toldCode is the code a track's language is given out with: a Croatian or a
// Serbian one by its ISO 639-1 code, its script and region kept ("hr" for
// "scr" and "hrv", "sr-Latn" for "scc-Latn"), any other as it is.
func toldCode(code string) string {
	if !toldByTwoLetters(code) {
		return code
	}
	return parseTag(code).String()
}

// toldByTwoLetters reports a code of Croatian or of Serbian.
func toldByTwoLetters(code string) bool {
	name := languageNames[primarySubtag(code)]
	return name == "Croatian" || name == "Serbian"
}

// toldName is the name a package gives a track of language, where the
// packager, with no name for a code of Croatian or Serbian, wrote the code
// itself: the language's name in its place ("scr (forced)" is "Croatian
// (forced)"), and of a title it kept beside the code what it says besides
// the language ("scr · Croatian" is "Croatian"). Any other name is as it is.
func toldName(name, language string) string {
	head, rest, more := strings.Cut(name, " ")
	if !toldByTwoLetters(language) || !sameLanguage(head, language) {
		return name
	}
	if more {
		rest = " " + rest
	}
	layout := leadingLayout.FindString(rest)
	rest = rest[len(layout):]
	suffix := nameSuffix.FindString(rest)
	title, titled := strings.CutPrefix(strings.TrimSuffix(rest, suffix), " · ")
	if !titled {
		return langDisplay(language) + layout + rest
	}
	said := readTitle(title, language)
	told := langDisplay(said.tag(language)) + layout
	if said.words != "" {
		told += " · " + said.words
	}
	return told + suffix
}

// uniqueRenamed are names, those renamed here (toldName) numbered where
// they read as another: a name that was not renamed stays as it is.
func uniqueRenamed(names []string, renamed []bool) []string {
	out := slices.Clone(names)
	used := make(map[string]bool, len(names))
	for i, name := range names {
		if !renamed[i] {
			used[name] = true
		}
	}
	for i, name := range names {
		if !renamed[i] {
			continue
		}
		base := nameNumber.ReplaceAllString(name, "")
		for n := 2; used[name]; n++ {
			name = fmt.Sprintf("%s (%d)", base, n)
		}
		used[name] = true
		out[i] = name
	}
	return out
}

// subtitleDisplayName is a subtitle track's name: trackDisplayName, and
// "(forced)" for a forced track whose name does not say so ("English
// (forced)"; "English · Forced" when its title did).
func subtitleDisplayName(language, title string, forced bool) string {
	name := trackDisplayName(language, title)
	if forced && !strings.Contains(strings.ToLower(name), "forced") {
		name += " (forced)"
	}
	return name
}

var (
	// leadingLayout is a channel layout between a name's language and its
	// title's words ("scr 5.1 · Commentary").
	leadingLayout = regexp.MustCompile(`^ [1-9]\.[0-2]\b`)
	// nameSuffix is what a name may end with after its title's words: that
	// it is forced, its layout, its number.
	nameSuffix = regexp.MustCompile(`(?i)( \(forced\)| [1-9]\.[0-2]| \(\d+\))*$`)
	// nameNumber is the number of a name that read as another.
	nameNumber = regexp.MustCompile(` \(\d+\)$`)
	// formatWords mark a title that describes the source's audio format -
	// a codec, a bitrate, a sample rate or depth ("AC3 5.1 @ 640 Kbps",
	// "DTS-HD MA 5.1"). Its words say nothing of the track but the script
	// and the region of its language that it names besides ("Português
	// (Brasil) - Dolby Digital 5.1").
	formatWords = regexp.MustCompile(`(?i)(^|[^a-z0-9])(dts(-hd)?|truehd|atmos|dolby|e?-?ac-?3|ddp?\+?|aac|flac|l?pcm|opus|mp3|vorbis|lossless|master audio|\d+ ?k?hz|\d* ?[km]bps|kb/s|\d+[- ]?bit)($|[^a-z0-9])`)
	// layoutWords are a channel layout, which goes from a title that says
	// more ("Commentary 5.1" is "Commentary"): the rendition is stereo.
	layoutWords = regexp.MustCompile(`(?i)(^|[^a-z0-9.])(?:mono|stereo|surround|[1-9]\.[0-2]|\d{1,2} ?ch(?:annels?)?)($|[^a-z0-9.])`)
	// emptyBrackets are what a layout in brackets leaves ("English (5.1)").
	emptyBrackets = regexp.MustCompile(`\(\s*\)|\[\s*\]|（\s*）`)
	// numberedTitle only numbers the track ("Track 2", "Audio Track 1",
	// "Audio", "2").
	numberedTitle = regexp.MustCompile(`(?i)^(?:audio|sound|track|stream|[\s#])*\d*$`)
	// codeTitle is a language code and no more ("eng", "en-US").
	codeTitle = regexp.MustCompile(`(?i)^[a-z]{2,3}([-_][a-z0-9]{1,8})*$`)
)

// titleWordsMax is how long what a title adds to a name may be, in
// characters; longer is cut at a word, as the packager cuts it.
const titleWordsMax = 40

// separators are what stands between a language's name and what a title
// says besides it ("English - Commentary", "English: SDH").
const separators = " \t-–—:·,|/"

// readTitle is what a track's title says besides its language: its words
// - "Commentary", "SDH" ("English (SDH)" on an English track), "Signs &
// Songs"; none for no title, a format, a number, the track's language by its
// name, its own name for it ("Deutsch") or a code of it, a code that names
// no language - and the script and the region of its language it names that
// the track's tag does not ("PT-BR", "Português (BR)", "Commentary (PT-BR)",
// "Chinese (Simplified)" on a "por" or a "chi" track: langtags.go), a
// format's title too ("PT-BR AC3 5.1").
func readTitle(title, language string) titleSays {
	raw := strings.TrimSpace(title)
	if raw == "" {
		return titleSays{}
	}
	if formatWords.MatchString(raw) {
		// The format's words go, and what the title says besides with
		// them; the script and the region the rest names stay.
		words := raw
		for formatWords.MatchString(words) {
			words = formatWords.ReplaceAllString(words, "${1} ${4}")
		}
		said := readTitle(words, language)
		said.words = ""
		return said
	}
	words := raw
	for layoutWords.MatchString(words) {
		words = layoutWords.ReplaceAllString(words, "${1}${2}")
	}
	words = emptyBrackets.ReplaceAllString(words, "")
	words = strings.Trim(strings.Join(strings.Fields(words), " "), separators)
	r := &titleReader{tag: parseTag(language), one: hasOneLanguage(language)}
	if words == "" || numberedTitle.MatchString(words) || r.names(words, false) {
		return r.says("")
	}
	if r.one {
		// The language's name or a code of it at the start ("Português
		// (BR)", "PT-BR (Forced)") and the brackets anywhere that say its
		// script or region ("Chinese (Simplified) · Converted", "Commentary
		// (PT-BR)", "[PT-BR]") go, then what says the language again
		// ("German · Deutsch"); a bracket left alone is its words: "English
		// (SDH)" is "SDH".
		rest, read := r.afterHead(words)
		if !read {
			rest = words
		}
		if without, took := r.withoutBrackets(rest); took {
			rest, read = without, true
		}
		if read {
			words = rest
			if r.names(words, false) {
				words = ""
			}
			if inner, after, ok := leadingBracket(words); ok && after == "" {
				words = strings.TrimSpace(inner)
			}
		}
	}
	if words == "" || numberedTitle.MatchString(words) {
		return r.says("")
	}
	return r.says(cutWords(words))
}

// cutWords is words no longer than titleWordsMax characters: cut at a word,
// as the packager cuts them, with an ellipsis.
func cutWords(words string) string {
	r := []rune(words)
	if len(r) <= titleWordsMax {
		return words
	}
	cut := string(r[:titleWordsMax+1])
	if i := strings.LastIndex(cut, " "); i >= 0 {
		cut = cut[:i]
	}
	if cut == "" {
		cut = string(r[:titleWordsMax])
	}
	if cr := []rune(cut); len(cr) > titleWordsMax {
		cut = string(cr[:titleWordsMax])
	}
	return strings.Trim(cut, separators) + "…"
}

// notOneLanguage are the codes that name no one language to follow:
// undetermined, no linguistic content, several, one with no code.
var notOneLanguage = map[string]bool{"und": true, "zxx": true, "mul": true, "mis": true}

// hasOneLanguage reports a code that names one language.
func hasOneLanguage(code string) bool {
	p := primarySubtag(code)
	return p != "" && !notOneLanguage[p]
}

// primarySubtag is the code's language subtag, lower-cased ("pt" of
// "PT_br").
func primarySubtag(code string) string {
	p, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(code)), "-")
	p, _, _ = strings.Cut(p, "_")
	return p
}

// languageNames are the English names of the languages a library carries,
// by ISO 639-2/T, 639-2/B and 639-1 code, and the withdrawn codes of
// Croatian (scr) and Serbian (scc) that older tools tag.
var languageNames = map[string]string{
	"eng": "English", "en": "English",
	"deu": "German", "ger": "German", "de": "German",
	"fra": "French", "fre": "French", "fr": "French",
	"spa": "Spanish", "es": "Spanish",
	"ita": "Italian", "it": "Italian",
	"jpn": "Japanese", "ja": "Japanese",
	"zho": "Chinese", "chi": "Chinese", "zh": "Chinese",
	"por": "Portuguese", "pt": "Portuguese",
	"rus": "Russian", "ru": "Russian",
	"nld": "Dutch", "dut": "Dutch", "nl": "Dutch",
	"kor": "Korean", "ko": "Korean",
	"pol": "Polish", "pl": "Polish",
	"swe": "Swedish", "sv": "Swedish",
	"nor": "Norwegian", "no": "Norwegian",
	"dan": "Danish", "da": "Danish",
	"fin": "Finnish", "fi": "Finnish",
	"tur": "Turkish", "tr": "Turkish",
	"ces": "Czech", "cze": "Czech", "cs": "Czech",
	"ell": "Greek", "gre": "Greek", "el": "Greek",
	"hun": "Hungarian", "hu": "Hungarian",
	"ron": "Romanian", "rum": "Romanian", "ro": "Romanian",
	"heb": "Hebrew", "he": "Hebrew",
	"ara": "Arabic", "ar": "Arabic",
	"hin": "Hindi", "hi": "Hindi",
	"tha": "Thai", "th": "Thai",
	"vie": "Vietnamese", "vi": "Vietnamese",
	"ukr": "Ukrainian", "uk": "Ukrainian",
	"gsw": "Swiss German",
	"hrv": "Croatian", "scr": "Croatian", "hr": "Croatian",
	"srp": "Serbian", "scc": "Serbian", "sr": "Serbian",
}

// endonyms are what a language is called in that language, where a source's
// title is likely to say it so ("Deutsch" on a German track), as the
// packager has them.
var endonyms = map[string]string{
	"Arabic": "العربية", "Chinese": "中文", "Czech": "Čeština", "Danish": "Dansk",
	"Dutch": "Nederlands", "Finnish": "Suomi", "French": "Français", "German": "Deutsch",
	"Greek": "Ελληνικά", "Hebrew": "עברית", "Hindi": "हिन्दी", "Hungarian": "Magyar",
	"Italian": "Italiano", "Japanese": "日本語", "Korean": "한국어", "Norwegian": "Norsk",
	"Polish": "Polski", "Portuguese": "Português", "Romanian": "Română", "Russian": "Русский",
	"Spanish": "Español", "Swedish": "Svenska", "Thai": "ไทย", "Turkish": "Türkçe",
	"Ukrainian": "Українська", "Vietnamese": "Tiếng Việt", "Croatian": "Hrvatski", "Serbian": "Српски",
}

// langDisplay names a language code in English ("eng", "en": "English"),
// with the script and the region it names in brackets, those it has names
// for, as the platforms name a language in their standard form ("pt-BR":
// "Portuguese (Brazil)", "zh-Hant-TW": "Chinese (Traditional, Taiwan)",
// "es-419": "Spanish (Latin America)"; never "Brazilian Portuguese"). "zxx"
// - no linguistic content, a film without dialogue - is "No dialogue",
// "mul" "Multiple languages", "mis" (a language with no code) "Other
// language"; "und" or none is "Unknown". A code it has no name for comes
// back as it is.
func langDisplay(code string) string {
	primary := primarySubtag(code)
	switch primary {
	case "", "und":
		return "Unknown"
	case "zxx":
		return "No dialogue"
	case "mul":
		return "Multiple languages"
	case "mis":
		return "Other language"
	}
	name, ok := languageNames[primary]
	if !ok {
		return code
	}
	if q := parseTag(code).qualifier(); q != "" {
		return name + " (" + q + ")"
	}
	return name
}
