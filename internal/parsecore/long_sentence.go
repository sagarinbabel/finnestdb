package parsecore

import (
	"strings"
	"unicode/utf8"
)

// Every word in a parse carries the full text of its first sentence. Captions,
// lyrics and word lists often have no .!? at all, so the whole paste comes back
// as one sentence and the response grows with the square of the text length.
// Sentences above maxSentenceChars are cut into pieces of about pieceChars;
// anything shorter is left alone.
const (
	maxSentenceChars = 1000
	pieceChars       = 300
)

// splitLongSentence cuts an overlong sentence into roughly equal pieces, only
// at spaces between tokens. Tokens are never changed, dropped or repeated, and
// joining the piece texts with a space gives back the original text.
func splitLongSentence(s parsedSentence) []parsedSentence {
	total := utf8.RuneCountInString(s.Text)
	if total <= maxSentenceChars {
		return []parsedSentence{s}
	}
	pieces := total / pieceChars
	out := make([]parsedSentence, 0, pieces)
	add := func(tokens []parsedToken, text string) {
		piece := s
		piece.Tokens, piece.Text = tokens, text
		out = append(out, piece)
	}

	startToken, startByte := 0, 0
	pos, chars := 0, 0 // where the current token starts in s.Text
	next := 1          // the next cut goes at or after next/pieces of the text
	for i, t := range s.Tokens {
		if strings.HasPrefix(s.Text[pos:], " ") {
			if next < pieces && chars >= next*total/pieces {
				add(s.Tokens[startToken:i], s.Text[startByte:pos])
				startToken, startByte = i, pos+1
				for chars >= next*total/pieces {
					next++
				}
			}
			pos++
			chars++
		}
		pos += len(t.Form)
		chars += utf8.RuneCountInString(t.Form)
	}
	add(s.Tokens[startToken:], s.Text[startByte:])
	return out
}
