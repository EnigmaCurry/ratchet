# Avatar videos

Turns a script into a vertical (9:16) MP4 of Ratchet's avatars talking to each
other: synthesised voices, mouths that follow the audio, captions that light up
word by word, and cuts between the speakers. It also makes presentations: up to
three avatars in cinema seats, talking over a video or pictures and over each
other (see [Presentations](#presentations-the-peanut-gallery)).

This is a side project that lives beside the Ratchet app. It uses the app's
real avatar code (`web/avatar.js`) and the same speech servers, but it does not
need a running Ratchet server and is not part of the built binary.

```sh
cp video/.env.example video/.env     # then set the addresses for your machine
just avatar-video render video/examples/park.txt
# -> video/out/park.mp4
```

## Requirements

- Node 20 or newer, `ffmpeg` (`FFMPEG` names the binary), and Chromium or Chrome
  (`CHROME` names the binary)
- A speech server: Caramel, Phonon, or both
- Optional: Ratchet's transcription sidecar (`deploy/transcribe`), for exact
  word timing

There are no npm packages to install.

## Commands

```sh
just avatar-video render SCRIPT [-o FILE.mp4]      # the whole video
just avatar-video still SCRIPT --at 12.5           # one frame as a PNG
just avatar-video check SCRIPT                     # parse only; no servers needed
just avatar-video converse SETUP [--render]        # let language models write the script
just avatar-video studio SCRIPT [--port 3000]      # audition the speech in a browser, then render
```

| Option | Meaning |
| --- | --- |
| `-o FILE` | Output file (default `video/out/<script name>.mp4`) |
| `--from S`, `--to S` | Render only part of the script, in seconds |
| `--fps N` | Frames a second (default 30) |
| `--width N` | 360, 720 or 1080 pixels wide (default 1080, so 1080 by 1920) |
| `--no-align` | Estimate word timing; do not call the transcription server |
| `--seed N` | Seed for blinks and glances, and for Caramel's voice |
| `--crf N` | x264 quality; lower is better (default 17) |
| `--gpu` | Let Chromium use the GPU rather than software rendering |

`render` also writes `<output>.timeline.json`: every word with its start and
end time, and every shot.

## Script format

```
# A comment.
@title A walk in the park
@set seed=7 gap=300
@cast CLAUDE head=ratchet voice=caramel-2-male name=Claude color=#ffc533
@cast QWEN head=crt voice=caramel-2-female name=Qwen

CLAUDE (happy): Hello Qwen. [pause 300] [thinking] Where do you run?
QWEN: On a disk. [cut CLAUDE] He looks surprised.
  A line with no label continues the previous speaker.
[shot split]
CLAUDE: Now we are both on screen.
```

| Syntax | Meaning |
| --- | --- |
| `@title TEXT` | Shown small at the top of the picture |
| `@cast NAME key=value ...` | Declares a character (see below) |
| `@set key=value ...` | `fps`; `gap` (silence between lines, ms, default 300; negative makes every line start over the end of the one before); `lead` and `tail` (silence at the start and end, ms); `seed`; `duck` (see Presentations) |
| `NAME:` | Starts a line for that character |
| `NAME (tone):` | Sets the tone for the line; without it the tone is `normal` |
| `[tone]` | Switches tone from that point to the end of the line |
| `[pause N]` | N milliseconds of silence |
| `[cut NAME]` | From the next word, show that character alone (a reaction shot) |
| `@say WORD = how to say it` | A pronunciation for this script only (see Pronunciations) |
| `[shot split]`, `[shot solo]` | Two characters on screen with the captions between them, or one at a time |
| `[next]` or a lone `/` | The next line starts here, over the rest of this one (see Talking over each other) |
| `[overlap N]` | At the start of a line: start N milliseconds before the line before it ends |
| `[point]`, `[palm]`, `[fist]`, `[rest]` | In the gallery: from the next word, point a finger up at the screen, turn a hand up, clench it, or put the hand back on the armrest |
| `@at T` | The next line starts at this time (seconds, or `m:ss`): of the film, or in the gallery of what is on the screen |
| `@wait N` | N seconds in which nobody speaks |

Cast options:

| Key | Meaning |
| --- | --- |
| `head` | The avatar: `ratchet`, `cyber`, `goldeneye`, `paddle`, `oscilloscope`, `crt`, `echo`, `nixie`, `trace`, `crease`, `axiom`, `shader` |
| `voice` | A voice of the speech server, e.g. `caramel-2-male`, or a Phonon voice |
| `name` | The name on screen (default: the label) |
| `color` | Colour of the character's captions |
| `config={...}` | The avatar's `avatar_config` JSON, as a bot row holds it. Must come last on the line |

Tones are `normal`, `thinking`, `happy`, `excited`, `serious` and `shout`. Only
Caramel voices act on them.

Each new line cuts to its speaker. A tag on a line of its own belongs to the
line before it, and takes effect when that line ends. In a split shot the
listener is dimmed.

Scripts written for the two-voice player this grew out of work unchanged: `MAN`
and `WOMAN` (or `MALE` and `FEMALE`) are a built-in cast.

## Talking over each other

Friends talking fast do not wait for each other to finish. Three things let a
line start while another is still being spoken:

```
CYBER: I think the lobster is / deeply misunderstood here.
GOLDENEYE: He ate a bus, Cyber.
RATCHET: [overlap 250] We're gonna need more butter.
```

- **A mark in the line being interrupted.** `/` (or `[next]`) is where the
  next speaker comes in: Goldeneye starts as Cyber says "deeply", and Cyber
  carries on underneath. The mark is placed on the word as it was really
  spoken, from the word timing (see How it works), so the overlap lands on the
  syllable however fast the take was read. A line with two marks brings in the
  next two lines.
- **`[overlap N]`** at the start of a line starts it N milliseconds before the
  line before it ends, for a reply that treads on the last word.
- **`@set gap=-150`** does that to every line.

`@at T` puts a line at an exact time instead, whatever else is being said.
Nobody talks over themselves: a line that would start while its own speaker is
still going waits for them. After an overlap, the next ordinary line starts
when everything before it has finished.

Each character's mouth follows its own voice. In the conversation scenes the
captions go to whoever started speaking last; in the gallery every speaker has
a row.

## Presentations: the peanut gallery

`@scene gallery` seats the cast in a row of cinema seats at the foot of the
picture, seen from the waist up, with a screen above them. They watch what is
on it and talk over it. What the hosts say is captioned in white at the foot
of the screen; what the video itself says is captioned in yellow at the top.

```
@title Attack of the Lobster
@scene gallery
@cast CYBER head=cyber voice=caramel-2-female
@cast GOLDENEYE head=goldeneye voice=caramel-2-male
@cast RATCHET head=ratchet voice=caramel-2-male

@play clips/lobster.mp4 from=12 to=1:40
@at 3.5
RATCHET: We're gonna need / more butter.
CYBER: He IS the butter.
@at 21
GOLDENEYE: Somebody call the coast guard.
@show slides/credits.png for=4
@wait
```

`just avatar-video render video/examples/gallery.txt` is a complete one, made
of pictures.

| Syntax | Meaning |
| --- | --- |
| `@scene gallery` | The cinema. The default, `@scene talk`, is the conversation described above |
| `@play FILE ...` | Start a video on the screen, at this point of the script |
| `@show FILE ...` | Put a picture on the screen (PNG, JPEG, WebP, GIF, SVG) |
| `@at T` | The next line starts T into what is on the screen (seconds, or `m:ss`). Later lines follow it as usual |
| `@wait` | Nobody speaks until the video ends (or the picture's `for` runs out). `@wait N`: for N seconds |

Paths are relative to the script. A file name with spaces goes in quotes.

| `@play` option | Meaning |
| --- | --- |
| `from=T`, `to=T` | The part of the video to play (default: all of it) |
| `volume=N` | Its loudness, in percent (default 100; 0 is silent) |
| `captions=...` | `auto` (default), `off`, or a `.srt` or `.vtt` file |
| `fit=cover\|contain` | `cover` (default) fills the screen and crops what does not fit; `contain` shows the whole picture over a blurred copy of itself |
| `focus=N` | With `cover`, which part to keep: 0 is the left edge, 50 the middle (default), 100 the right |

`@show` takes `fit`, `focus` and `for=T` (how long it stays; without it, until
something replaces it).

How it behaves:

- A video or picture stays up until it ends, the next one starts, or the film
  does. With nothing on it, the screen shows the title. A video that is cut
  short by the end of the script simply stops there; end with `@wait` to see
  it out.
- The screen is nearly square (360 by 456 of the picture's 360 by 640), so a
  widescreen video loses its sides with `cover`. Use `focus` to choose which,
  or `fit=contain`.
- **Sound.** The video's sound plays under the hosts and is turned down while
  any of them speaks: to 35 percent, or `@set duck=N`.
- **The video's dialogue** (`captions=auto`) comes from a `.srt` or `.vtt`
  file with the video's name beside it, if there is one; otherwise the
  transcription sidecar listens to the part that is played. With neither there
  are no yellow captions, and the build says so.
- **The cast.** One to three characters, with the heads `cyber`, `goldeneye`
  and `ratchet`: those are the ones with bodies. They sit in cast order, left
  to right. Each looks at whoever else is speaking, glances at the one they
  are answering, and otherwise watches the screen.
- `[cut]` and `[shot]` do nothing here: everybody is always in the picture.

In the studio the preview plays the video itself, so the browser must be able
to play that file (MP4 with H.264 is the safe choice). The final render does
not depend on the browser's codecs: ffmpeg turns the video into one picture
per frame. `film` fetches the videos and pictures from the studio along with
the sound, and `--save` keeps them.

## Studio: auditioning the speech

The speech model is uneven: the same words come out well on one try and badly
on the next. The studio is a local web page for sorting that out before the
video is rendered.

```sh
just avatar-video studio video/examples/park.txt --port 3000
# studio: http://127.0.0.1:3000/
```

It makes a first pass of all the speech, then shows:

- **A live preview.** The same stage the renderer films, played in your browser
  in real time with the audio. Nothing is rendered for it, so it is ready as
  soon as the speech is, and it follows every change.
- **A timeline** with one lane per character and a block per speech clip.
  Click a block to hear it; click empty space to move the playhead.
- **The clips**, in order. A clip is one request to the speech server: a line,
  or a part of a line where the tone changes. For each:
  - **Play** plays just that clip in the preview, and becomes **Stop** while
    it plays.
  - **Re-roll (bad)** asks for a new reading and plays it when it arrives.
  - **Lock (good)** keeps the reading. A locked clip cannot be re-rolled until
    it is unlocked.
  - **‹ take n of m ›** goes back to an earlier reading. Every take is kept.
- **Re-roll unlocked** re-rolls every clip that is not locked, and **Lock all**
  locks them all.
- **Final render** renders the MP4 in the background (to `video/out/`, or the
  `-o` file) with a progress bar, and then links to it. `--width`, `--crf`,
  `--fps` and `--gpu` apply to it.
- **Edit** (or `E`) on a clip changes its words and its style (tone). It
  rewrites that clip's line in the script file, on one row; tags such as
  `[pause 500]` and `[cut NAME]` can be typed in the text. An edited clip is a
  new clip: it gets new takes, and the old takes and lock do not carry over.
- Each clip shows how loud its speech is. The Caramel voices, the female one
  most, sometimes read a whole take in a whisper; a take under -25 dB is
  marked **quiet**, and a re-roll that comes out quiet is retried up to three
  more times, keeping the loudest. Set `QUIET_DB` to move the mark.
- **Pronunciations** edits how words are spelled for the voice (see below).
- **Reload script** reads the script file again after you edit it; the studio
  also notices by itself within a couple of seconds. Clips whose words did not
  change keep their takes and locks.

Keys: `↑` `↓` choose a clip, `Space` plays or stops it, `L` locks, `R` re-rolls,
`P` previews the whole video.

The choices are saved beside the script as `<script>.takes.json`, and
`render` uses them, so a later `just avatar-video render` gives the video you
approved. A re-roll is a new random seed for that clip; on Caramel a seed
always gives the same audio. Without a takes file each clip's seed follows
from the script's `seed` and the clip's words.

The studio listens on `127.0.0.1` only and has no login.

### In a Ratchet Pod

The studio is made to run in a Pod and be used through
[Pod Preview](../docs/setup.md#pod-preview): start it in the Pod's terminal,
open **🌐 Preview**, and enter the port. The Pod needs:

- this repository and Node 20 or newer;
- Chromium: the sandbox image's `ratchet-chromium` is found automatically;
- `ffmpeg` for the final render (the preview and auditions work without it).
  The sandbox image has it; a Pod whose image predates that needs the image
  rebuilt (`just sandbox-image`, or `just install`) and its container
  restarted;
- network access to the speech server, and its address and key in `video/.env`.

## Rendering on another machine

The studio can run where the voices are (a Ratchet Pod) while the pictures are
drawn where the processors are. `film` takes a studio's finished sound and
timing, with the takes chosen there, and only draws: it makes no speech and
needs no speech server.

```
node video/cli.mjs film ssh://video.ratchet:3000 -o film.mp4
```

The source is a running studio (`http://host:port`, or `ssh://host[:port]` to
reach one through SSH) or a folder saved earlier with `--save DIR`.

## Rendering in parallel

Photographing a frame takes the browser about a tenth of a second at full
size, whatever is in it, so `render`, `film` and the studio's Final render cut
the film into parts and draw several at once, each in its own browser. A cut
falls only where a change of shot leaves nobody from the old picture in the
new one, so no character's motion is seen to restart. `--jobs N` sets how many
browsers run (default: a third of the processors, at most 10). The parts are
planned from the timeline alone, so the count does not change the film.

## Voices through Ratchet

In a Ratchet Pod, switch on **Pod Settings → Access → Allow speech from this
Pod** and the tool can use every voice the Ratchet server has, with nothing to
configure: Ratchet keeps a relay on the Pod's loopback
(see `docs/pod-speech.md`). `node video/cli.mjs voices` lists them.

A voice is spoken through Ratchet when no server is set for it: any
non-Caramel voice without `PHONON_URL`, and the Caramel voices without
`CARAMEL_URL`. Through Ratchet there is no seed, so a take cannot be made
again once its cached audio is gone; with `CARAMEL_URL` set, the Caramel
voices keep their repeatable takes.

## Pronunciations

When the voice says a word wrongly, a pronunciation rule spells it the way it
sounds: `doctl` is sent to the voice as `Doe cuttle`. Only the text sent to the
speech server changes; captions keep the written word.

Rules come from three places; a later one wins where two name the same word:

1. **Your Ratchet account.** In a Ratchet Pod, Ratchet keeps the Pod owner's
   pronunciation guide (Settings) in `/workspace/.ratchet/tts-pronunciations.json`
   and rewrites it whenever the guide is saved. The tool reads it, and a running
   studio re-makes the affected clips within a couple of seconds. Outside a
   Pod, Ratchet's two built-in rules stand in for it.
2. **The tool's own file**, `video/pronunciations.json` (ignored by git): a JSON
   list of `{"term": "...", "spoken": "..."}`. The studio's **Pronunciations**
   button edits it and shows the account's rules beside it.
3. **`@say WORD = how to say it`** in a script, for that script alone.

A clip whose spoken text changes is a new clip: a lock on the old reading does
not carry over. A clip that a rule changed shows what was sent to the voice.
Matching is Ratchet's: whole words only, case ignored, the longest term first.

## Conversations written by language models

`converse` lets two or more language models talk to each other and writes
what they say as a script. It reads a *setup file*: the `@` lines of a script
with nothing said yet, where each character also has a brain.

```
@title Tabs or spaces
@topic Whether source code should be indented with tabs or with spaces.
@set turns=3
@cast CLAUDE head=trace voice=caramel-2-male brain=claude stance="Argue for spaces."
@cast QWEN head=nixie voice=caramel-2-female brain=openai url=http://127.0.0.1:8012/v1 model=qwen4-35b-a3b stance="Argue for tabs."
```

```sh
just avatar-video converse video/examples/debate.setup.txt           # writes video/out/debate-<time>.txt
just avatar-video converse video/examples/debate.setup.txt --render  # and films it
```

| Option | Meaning |
| --- | --- |
| `--turns N` | Turns each (default 6, or the setup's `@set turns`) |
| `-o FILE` | The script to write |
| `--render` | Film the script when it is finished; the render options apply |

Extra cast options, read only by `converse`:

| Key | Meaning |
| --- | --- |
| `brain` | `claude`: Claude through the Claude Code command. `openai`: any OpenAI-compatible chat server (llama.cpp, Ollama, vLLM, a hosted API) |
| `model` | Model name (optional for `claude`) |
| `url` | For `openai`: the server's base address ending in `/v1` (default `LLM_URL`). The key, if one is needed, is `LLM_API_KEY` |
| `about` | Who this is, told to everyone, e.g. `"Qwen, an open-weights model from Alibaba"` |
| `stance` | A private brief that only this character sees. Give each side one for a debate |

`@topic` sets the subject for everyone. Without it the models choose what to
talk about.

How a conversation runs:

- The characters speak in cast order, round and round. Each model sees only its
  own side: what the others said arrives as its next message. With three or
  more, each message says who spoke.
- Every model is told the truth about the setting: who the others are, that no
  person is taking part, and that it will be watched later as a video.
- Each model chooses its own tones and pauses. Markdown, unknown tags and any
  thinking text are removed. Pauses up to a second are moved to 200, 500 or
  900 ms, and no pause is longer than three seconds.
- `claude` runs with no tools, none of your settings and an empty working
  directory. Nothing a model writes is run; it is only spoken.
- The script is written turn by turn, so an interrupted run keeps what it has.
  A turn that fails or comes back empty is tried once more.

The result is an ordinary script: edit it, add `[cut NAME]` or `[shot split]`,
and render it again. The speech you did not change comes from the cache.

## Configuration

Set these in the environment or in `video/.env` (ignored by git; the
environment wins).

| Variable | Meaning |
| --- | --- |
| `CARAMEL_URL`, `CARAMEL_API_KEY` | Caramel server and its bearer key |
| `PHONON_URL` | Phonon server, for voices that are not Caramel's |
| (none) | In a Ratchet Pod that allows speech, a voice with no server set above is spoken through Ratchet |
| `STT_URL`, `STT_API_KEY` | Transcription sidecar, e.g. `http://127.0.0.1:8091/v1` |
| `CHROME` | Browser binary (default: the first found of `chromium`, `chromium-browser`, `google-chrome`, `ratchet-chromium`) |
| `FFMPEG` | ffmpeg binary (default `ffmpeg`) |
| `LLM_URL`, `LLM_MODEL`, `LLM_API_KEY` | Defaults for `brain=openai` characters |

An address may be `ssh://[user@]host[:port]`, the form Ratchet itself accepts:
the service is bound to localhost on that host and is reached through an SSH
port forward for the length of the run. SSH must be able to connect without
asking anything.

## How it works

1. **Speech.** Each line is split where the tone changes (Caramel takes one
   tone per request) and synthesised. Pauses of 200, 500 and 900 ms stay inside
   a Caramel request; other lengths are silence added locally. Clips are cached
   in `video/.cache/`, so a second render of the same words asks for nothing.
2. **Word timing.** Neither speech server reports when words are spoken. Each
   clip is sent to the transcription sidecar, which returns the words it heard
   with times, and those are matched to the script's words. A word it misheard
   is placed between its correctly heard neighbours. If the sidecar is absent,
   or it recognised fewer than half of a clip's words, that clip's timing is
   estimated from where the audio is loud. The same timing places a line
   that comes in at a `/` mark.
3. **Mouth.** The avatars are driven the way the app drives them: by loudness
   and by the balance of two frequency bands, computed here for every video
   frame from each character's own speech, so two can talk at once.
4. **Picture.** A headless Chromium loads `video/stage/`: one frame per
   character, each running the real `avatarTV`, plus the captions. The page's
   clock, `requestAnimationFrame`, `Math.random` and CSS animations are
   replaced by a virtual clock (`stage/prelude.js`). The renderer moves that
   clock one frame at a time, takes a screenshot of each, and pipes them to
   ffmpeg with the audio. Rendering is slower than real time (roughly 7 frames
   a second with software rendering) and drops no frames.

In the gallery the avatars are the same ones, drawing their usual picture out
of sight. Each frame the head and neck are copied from it and the backdrop
removed (`stage/actor.js`). The body under each head is drawn by
`stage/bodies.js`, in that head's own manner:

| Head | Body |
| --- | --- |
| `cyber` | a plum uniform with a crossing front, in pixels the size of the head's |
| `goldeneye` | an olive flight jacket: a flat-shaded mesh of triangles |
| `ratchet` | an armoured machine: dark facets with luminous edges |

All three sit the same way, on one skeleton (`armPath`), seen from a little
above: shoulders that slope and round over, and arms that either lie along an
armrest, the forearm coming toward us with a hand flat on its end, or are
drawn in across the lap, the hand lying on it (`arms` in `RIG`). Every arm
ends in a whole hand. A hand on an armrest gestures: it
lifts to point a finger up at the screen, turns palm up, or clenches, and
goes back. Every hand is one jointed model (`handMesh`: a palm, a thumb and
four fingers of three bones each), posed by the shapes in `HANDS` and drawn
in each body's own style. A line says when with `[point]`, `[palm]`,
`[fist]` and `[rest]`,
each lasting until the next of them or the end of the line. A line of a second
or more without any may get a gesture of its own; start it with `[rest]` to
keep the hands still. A body is two
pictures: one behind the head, and the lip of its collar over the neck. They
are drawn once and kept, and drawn again only when the light from the screen
changes: the screen's average colour is followed slowly and lights the row.
`RIG` also says how big each head is and where its neck meets its body.
Seated, cyber and ratchet draw only their heads
(`avatarTV.setForm("seated")` in `web/avatar.js`); ratchet's neck is two pairs
of rails from its jaw down to the body's mounting ring, so they follow the head.

To adjust a rig by eye, add `?tune` to the studio's address: sliders appear
over the screen, with the numbers to copy back into `RIG`. `?silhouette` fills
the bodies with one flat colour, to judge how they sit. Seating another
head means writing it a body there. The heads turn because the avatars follow
a pointer over their set, and the stage moves one.

The same script, seed and takes give the same video.

## Limits

- The avatars draw at up to 720 pixels square and are scaled up to fill a
  1080-pixel-wide picture.
- The avatars have no expressions of their own: a tone changes the voice, not
  the face.
- A gallery film is drawn by one browser, not in parallel: everybody is on
  screen throughout, so there is nowhere to cut it into parts.
- Only `cyber`, `goldeneye` and `ratchet` have bodies for the gallery.
- Word alignment asks for English.

## Files

| Path | What it is |
| --- | --- |
| `cli.mjs` | The command |
| `lib/script.mjs` | Script parser |
| `lib/converse.mjs` | Conversation writer and its brains |
| `lib/tts.mjs` | Speech clients and clip cache |
| `lib/align.mjs` | Word timing: alignment and the estimate |
| `lib/timeline.mjs` | Audio tracks and their mix, captions, shots, the screen and mouth data |
| `lib/media.mjs` | The gallery's videos and pictures: ffmpeg, subtitles |
| `lib/render.mjs` | Chromium driver and ffmpeg |
| `lib/takes.mjs` | Which reading of each clip is used |
| `lib/pronounce.mjs` | Pronunciation rules |
| `lib/studio.mjs`, `studio/` | The studio server and its page |
| `lib/tunnel.mjs` | `ssh://` addresses |
| `stage/` | The page that is filmed (`gallery.js`: the cinema and the bodies) |
| `examples/` | Sample scripts |
