// Turns HEIC photos into JPGs off the main thread.
importScripts('/lib/libheif.js');
let ready;
const has = (b, s) => {
  const m = [...s].map(c => c.charCodeAt(0));
  const end = Math.min(b.length, 1 << 20);
  for (const step of [1, 2]) // the colour profile name can be 8-bit or 16-bit text
    outer: for (let i = 0; i < end - m.length * step; i++) {
      for (let k = 0; k < m.length; k++) if (b[i + k * step] !== m[k]) continue outer;
      return true;
    }
  return false;
};
onmessage = async e => {
  try {
    const bytes = new Uint8Array(e.data);
    const lib = await (ready ||= fetch('/lib/libheif.wasm').then(r => r.arrayBuffer()).then(wasmBinary => libheif({ wasmBinary })));
    const img = new lib.HeifDecoder().decode(bytes)[0];
    if (!img) throw new Error('no picture inside');
    const w = img.get_width(), h = img.get_height();
    const colorSpace = has(bytes, 'Display P3') ? 'display-p3' : 'srgb';
    const canvas = new OffscreenCanvas(w, h);
    const ctx = canvas.getContext('2d', { colorSpace, alpha: false });
    const data = new ImageData(w, h, { colorSpace });
    await new Promise((ok, no) => img.display(data, d => d ? ok() : no(new Error('could not decode'))));
    img.free();
    ctx.putImageData(data, 0, 0);
    postMessage({ blob: await canvas.convertToBlob({ type: 'image/jpeg', quality: 0.92 }) });
  } catch (err) {
    postMessage({ error: String(err) });
  }
};
