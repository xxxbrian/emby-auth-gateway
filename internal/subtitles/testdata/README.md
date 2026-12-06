# Subtitle fixture

`indexed-subtitles.mkv` is a 783-byte local FFmpeg-generated Matroska file with no
video, audio, credentials or upstream account content.

- Stream 0: SubRip, `eng`, "English first cue" / "English later cue".
- Stream 1: SubRip, `chi`, "第一句中文字幕" / "后面的中文字幕".
- Both tracks have cues at 1.000–2.500 s and 20.000–21.000 s.

Muxed from two UTF-8 SRT inputs with `-map 0:0 -map 1:0 -c:s srt`, explicit
`language=eng`/`language=chi` metadata and `-fflags +bitexact`.

`fixture/main.go` is the deterministic upstream for the Web closure: it reports
DVD-style stream indexes and serves a WebVTT document per subtitle stream plus one
external English track. `internal/subtitles` tests read the MKV directly and use
FFmpeg to turn each track into that document, covering both languages and later
cues.
