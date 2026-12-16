// One character: the real avatarTV from web/avatar.js in its own frame (the
// module keeps one TV per page, so each character gets a page). The stage
// tells it, frame by frame, whether it is speaking and how loud.

import { avatarTV } from "/avatar.js";

const q = new URLSearchParams(location.search);
const id = q.get("id") || "actor";
const name = q.get("name") || id;
const head = q.get("head") || "ratchet";
const config = q.get("config") || "";

let state = null; // { rms, low, high, text, key } while speaking

avatarTV.mount(document.getElementById("avatar-tv-dock"));
avatarTV.setFrameThrottle(false); // the stage steps the clock: draw every frame
avatarTV.setShadersAllowed(true);
avatarTV.setSidebarCollapsedCb(() => false);
avatarTV.setSampleSpeech(() => {
  if (!state) return null;
  const words = state.text.split(/\s+/).filter(Boolean);
  return {
    speaking: true,
    hasActiveAudio: true,
    analyserDead: false,
    rms: state.rms,
    lowBand: state.low,
    highBand: state.high,
    botId: id,
    botName: name,
    kind: "direct",
    headId: head,
    text: state.text,
    queueDepth: 0,
    utteranceKey: state.key + "\0" + state.text,
    words,
    wordCount: state.spoken,
    totalWords: words.length,
  };
});

function sync() {
  avatarTV.syncMeta({
    speaking: !!state,
    collapsed: false,
    popped: false,
    label: name,
    channelNum: 1,
    queueDepth: 0,
    jumpable: false,
    botId: id,
    headId: head,
    avatarConfig: config,
    botBusy: false,
    captionText: "",
    captionLive: false,
    captionBotId: id,
    isPreview: false,
  });
}
sync();

window.actor = {
  // next: null while silent, or { rms, low, high, text, key, spoken }.
  set(next) {
    const changed = !!next !== !!state;
    state = next;
    if (changed) sync();
  },
};
