# Subtitle fixture

`indexed-subtitles.mkv` is a 783-byte local FFmpeg-generated Matroska file.
It contains no video, audio, credentials, or content from an upstream account.

- Stream index 0: SubRip, `eng`, "English first cue" / "English later cue".
- Stream index 1: SubRip, `chi`, "第一句中文字幕" / "后面的中文字幕".
- Both tracks have cues at 1.000–2.500 seconds and 20.000–21.000 seconds.

It was muxed from two tiny UTF-8 SRT inputs with `-map 0:0 -map 1:0 -c:s srt`,
explicit `language=eng` / `language=chi` stream metadata, and `-fflags +bitexact`.

`fixture/main.go` is the deterministic local upstream used by the Web subtitle
browser closure. It reports the DVD-style stream indexes used by the gateway and
serves an ordinary WebVTT document for every subtitle stream: Chinese and
English embedded documents plus one external English track.

`internal/subtitles` tests read the committed Matroska file directly and use
FFmpeg to turn each language track into the same kind of upstream document, so
both languages and their later cues stay covered without a container reader in
the gateway.
