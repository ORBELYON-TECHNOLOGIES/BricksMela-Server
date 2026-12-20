// BricksMela support email (SUP-02): Cloudflare Email Routing sends mail for
// support@bricksmela.com to this Email Worker, which forwards the raw message
// to the API signed with a shared secret. The API turns it into a ticket.
//
// Secrets (wrangler secret put): SUPPORT_EMAIL_SECRET (same value as the
// API's BM_SUPPORT_EMAIL_SECRET). Variables: API_URL, FALLBACK_ADDRESS (a
// verified destination that receives the email if the API cannot take it,
// so no message is ever lost).

const MAX_BYTES = 256 * 1024;

const encoder = new TextEncoder();

function hex(buffer) {
  return [...new Uint8Array(buffer)].map((b) => b.toString(16).padStart(2, "0")).join("");
}

// HMAC-SHA256 over "timestamp." followed by the raw message.
export async function sign(secret, timestamp, raw) {
  const key = await crypto.subtle.importKey("raw", encoder.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, [
    "sign",
  ]);
  const prefix = encoder.encode(timestamp + ".");
  const data = new Uint8Array(prefix.length + raw.byteLength);
  data.set(prefix, 0);
  data.set(new Uint8Array(raw), prefix.length);
  return hex(await crypto.subtle.sign("HMAC", key, data));
}

export default {
  async email(message, env) {
    if (message.rawSize > MAX_BYTES) {
      message.setReject("Message too large. Please write without attachments, or use Help in the app.");
      return;
    }
    const raw = await new Response(message.raw).arrayBuffer();
    const timestamp = Math.floor(Date.now() / 1000).toString();
    try {
      const res = await fetch(env.API_URL + "/v1/webhooks/support-email", {
        method: "POST",
        headers: {
          "Content-Type": "message/rfc822",
          "X-BM-Timestamp": timestamp,
          "X-BM-Signature": await sign(env.SUPPORT_EMAIL_SECRET, timestamp, raw),
        },
        body: raw,
      });
      if (res.ok) return;
      // 4xx other than rate limiting will not succeed on retry either.
      if (res.status >= 400 && res.status < 500 && res.status !== 429) {
        console.log("support email refused", res.status);
      }
    } catch (err) {
      console.log("support API unreachable", String(err));
    }
    // The API did not take it: a person still receives the email.
    await message.forward(env.FALLBACK_ADDRESS);
  },
};
