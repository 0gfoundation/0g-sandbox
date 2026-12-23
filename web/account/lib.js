export function requestMessage({ method, target, bodySha256, signer, nonce, now }) {
  return JSON.stringify({ action: `${method}:${target}`, body_sha256: bodySha256, expires_at: now + 240, nonce, payload: {}, provider: signer, resource_id: '' });
}
