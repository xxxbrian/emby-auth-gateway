# Subtitle fixture

`indexed-subtitles.mkv` is a 783-byte local FFmpeg-generated Matroska file with no
video, audio, credentials or upstream content. Stream 0: SubRip `eng` ("English
first cue" / "English later cue"); stream 1 SubRip `chi` ("第一句中文字幕" /
"后面的中文字幕"); cues at 1.000–2.500 s and 20.000–21.000 s, muxed with
`-map 0:0 -map 1:0 -c:s srt -fflags +bitexact`.

`fixture/main.go` is the deterministic upstream for the Web closure: DVD-style
indexes and a WebVTT document per subtitle stream plus one external English track.
`internal/subtitles` tests read the MKV directly and cover both languages, later
cues included, via FFmpeg.
