// The pay page's remote signer (NIP-46): everything that needs keys, NIP-44
// and the relay protocol comes from nostr-tools, the QR code from
// qrcode-generator. This file only ties them to what the page asks for.
// build.sh bundles it into internal/web/signer.js, which the page loads when
// a visitor asks to connect a remote signer.
import { generateSecretKey, getPublicKey } from 'nostr-tools/pure';
import { BunkerSigner, BUNKER_REGEX, parseBunkerInput, createNostrConnectURI } from 'nostr-tools/nip46';
import qrcode from 'qrcode-generator';

// A person has to pick up a phone and approve: longer than the library's 30 s.
const WAIT = 120_000;

function hex(bytes) { return Array.from(bytes, b => b.toString(16).padStart(2, '0')).join(''); }

// wrap is what the page uses like a browser extension (NIP-07).
function wrap(s) {
  return {
    getPublicKey: () => s.getPublicKey(),
    signEvent: (ev) => s.signEvent(ev),
    close: () => s.close(),
  };
}

// bunker connects to the signer a bunker:// address names. onauth is called
// with a web address when the signer wants its owner to approve there. meta
// ({name, url}) tells the signer who asks, which such an address cannot.
export async function bunker(address, onauth, meta) {
  address = address.trim();
  // only the address itself: anything else the library would look up as a
  // name on somebody's web server
  if (!BUNKER_REGEX.test(address)) throw new Error('not a bunker:// address');
  const bp = await parseBunkerInput(address);
  if (!bp || !bp.relays.length) throw new Error('the bunker:// address names no relay');
  const s = BunkerSigner.fromBunker(generateSecretKey(), bp, { onauth, timeout: WAIT });
  try {
    await s.connect(meta);
    await s.getPublicKey();
  } catch (e) {
    s.close();
    throw e;
  }
  return wrap(s);
}

// offer makes a nostrconnect:// address for a signer to answer on relays.
// It returns the address and wait(), which resolves once a signer answered,
// or rejects when signal is aborted. The key and the secret made here stay
// in this page.
export function offer({ relays, name, url, perms, onauth, signal }) {
  const sk = generateSecretKey();
  const uri = createNostrConnectURI({ clientPubkey: getPublicKey(sk), relays, secret: hex(crypto.getRandomValues(new Uint8Array(16))), perms, name, url });
  return {
    uri,
    wait: async () => {
      const s = await BunkerSigner.fromURI(sk, uri, { onauth, timeout: WAIT }, signal);
      try {
        await s.getPublicKey();
      } catch (e) {
        s.close();
        throw e;
      }
      return wrap(s);
    },
  };
}

// qr is text as a QR code: an SVG made of nothing but numbers.
export function qr(text) {
  const q = qrcode(0, 'L');
  q.addData(text);
  q.make();
  const n = q.getModuleCount(), quiet = 4;
  let d = '';
  for (let r = 0; r < n; r++) for (let c = 0; c < n; c++) if (q.isDark(r, c)) d += `M${c + quiet} ${r + quiet}h1v1h-1z`;
  const size = n + 2 * quiet;
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${size} ${size}" shape-rendering="crispEdges"><rect width="${size}" height="${size}" fill="#fff"/><path d="${d}" fill="#000"/></svg>`;
}
