#!/bin/sh
set -eu

out=${1:?Usage: vk_audio_fixtures.sh OUTPUT_DIR}
mkdir -p "$out"

encode() {
    ffmpeg -nostdin -hide_banner -loglevel error -n "$@"
}

voice() {
    encode -f lavfi -i "aevalsrc=0.16*sin(2*PI*440*t)*(0.5+0.5*sin(2*PI*3*t)):s=48000:d=$2" \
        -c:a libopus -application voip -b:a 32k -metadata title="Synthetic $1" "$out/$1.ogg"
}

stereo() {
    encode -f lavfi -i "aevalsrc=0.15*sin(2*PI*330*t)|0.15*sin(2*PI*550*t):s=48000:d=$2:c=stereo" \
        -c:a pcm_s16le -metadata title="Synthetic $1" -metadata artist="Local audio probe" "$out/$1.wav"
    encode -i "$out/$1.wav" -c:a flac "$out/$1.flac"
    encode -i "$out/$1.wav" -c:a libmp3lame -b:a 192k "$out/$1.mp3"
    encode -i "$out/$1.wav" -c:a aac -b:a 192k -movflags +faststart "$out/$1.m4a"
}

verify() {
    path=$1 codec=$2 seconds=$3 channels=$4 title=$5
    info=$(ffprobe -v error -show_entries \
        stream=codec_type,codec_name,channels,sample_rate:stream_tags=title:format=duration,size:format_tags=title,artist \
        -of default=noprint_wrappers=1 "$path")
    printf '%s\n%s\n' "${path##*/}" "$info"
    printf '%s\n' "$info" | awk -F= -v codec="$codec" -v seconds="$seconds" -v channels="$channels" -v title="$title" '
        $1=="codec_type" { streams++; audio=($2=="audio") }
        $1=="codec_name" { correct_codec=($2==codec) }
        $1=="channels" { correct_channels=($2==channels) }
        $1=="sample_rate" { rate=($2==48000) }
        $1=="duration" { duration=($2 >= seconds-0.1 && $2 <= seconds+0.1) }
        $1=="size" { size=($2>0) }
        tolower($1)=="tag:title" && $2==title { tagged=1 }
        END { exit !(streams==1 && audio && correct_codec && correct_channels && rate && duration && size && tagged) }
    '
}

voice voice-short 7
voice voice-long 150
stereo stereo-short 12
stereo stereo-long 420

verify "$out/voice-short.ogg" opus 7 1 "Synthetic voice-short"
verify "$out/voice-long.ogg" opus 150 1 "Synthetic voice-long"
for length in short long; do
    seconds=12
    if [ "$length" = long ]; then seconds=420; fi
    for format in wav flac mp3 m4a; do
        case "$format" in
            wav) codec=pcm_s16le ;;
            flac) codec=flac ;;
            mp3) codec=mp3 ;;
            m4a) codec=aac ;;
        esac
        verify "$out/stereo-$length.$format" "$codec" "$seconds" 2 "Synthetic stereo-$length"
    done
    # Совпадение декодированного PCM подтверждает, что FLAC сохранил сигнал WAV без потерь.
    wav_hash=$(ffmpeg -nostdin -v error -i "$out/stereo-$length.wav" -map 0:a:0 -f hash -)
    flac_hash=$(ffmpeg -nostdin -v error -i "$out/stereo-$length.flac" -map 0:a:0 -f hash -)
    test "$wav_hash" = "$flac_hash"
done
for file in "$out"/voice-*.ogg "$out"/stereo-*.mp3 "$out"/stereo-*.m4a; do
    ffmpeg -nostdin -v error -xerror -i "$file" -map 0:a:0 -f null -
done
