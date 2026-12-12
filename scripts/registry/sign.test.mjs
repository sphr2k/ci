import { test } from 'node:test'
import assert from 'node:assert/strict'
import { sign, provenance } from './sign.mjs'

const image = 'ghcr.io/example/image'
const digest = 'sha256:' + 'a'.repeat(64)
const approval = 'https://example.org/approval'
const predicate = { sequence: 5 }
const result = { bundle: { verificationMaterial: { timestampVerificationData: { rfc3161Timestamps: [{}] } } } }

for (const [type, body] of [[provenance, undefined], [approval, predicate]]) {
  test('use only GitHub TSA and skip managed storage for ' + type, async () => {
    const method = body ? 'attest' : 'attestProvenance'
    const bundle = await sign(image, digest, type, body, {
      [method]: async options => {
        assert.deepEqual(options, {
          token: '', skipWrite: true, sigstore: 'github',
          subjects: [{ name: image, digest: { sha256: digest.slice(7) } }],
          ...(body ? { predicateType: type, predicate: body } : {})
        })
        return result
      }
    })
    assert.deepEqual(bundle, result.bundle)
  })
}

test('invalid input, unexpected storage and incomplete timestamp evidence fail closed', async () => {
  await assert.rejects(sign(image, 'sha256:abc', provenance, undefined, {}), assert.AssertionError)
  await assert.rejects(sign(image, digest, provenance, predicate, {}), assert.AssertionError)
  await assert.rejects(sign(image, digest, approval, undefined, {}), assert.AssertionError)
  for (const response of [{ ...result, attestationID: 1 }, { bundle: { verificationMaterial: {} } },
    { bundle: { verificationMaterial: { ...result.bundle.verificationMaterial, tlogEntries: [{}] } } }]) {
    await assert.rejects(sign(image, digest, provenance, undefined, { attestProvenance: async () => response }))
  }
})

test('an outage never switches the signing instance', async () => {
  let calls = 0
  await assert.rejects(sign(image, digest, provenance, undefined, {
    attestProvenance: async () => { calls++; throw Error('unavailable') }
  }), /unavailable/)
  assert.equal(calls, 1)
})
