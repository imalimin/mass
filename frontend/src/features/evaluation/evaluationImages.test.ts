import { describe, expect, it, vi } from 'vitest'
import { makeCase, makeTurn, turnImages } from './datasetImport'
import {
  sniffImageMediaType,
  transloadDatasetImages,
  uploadEvaluationImageFromURL,
} from './evaluationImages'

const PNG_BYTES = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d])
const JPEG_BYTES = new Uint8Array([0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10])

describe('evaluationImages', () => {
  it('sniffs PNG and JPEG magic bytes accurately', () => {
    expect(sniffImageMediaType(PNG_BYTES)).toBe('image/png')
    expect(sniffImageMediaType(JPEG_BYTES)).toBe('image/jpeg')
    expect(sniffImageMediaType(new Uint8Array([1, 2, 3, 4]))).toBe('')
  })

  it('imports external public image URL via server TOS transload endpoint', async () => {
    const space = 'aaaaaaaaaaaaaaaa'
    const tosURL = `/api/v1/spaces/${space}/evaluation/images/11111111-2222-3333-4444-555555555555.png`
    const importMock = vi.fn(async () => ({
      url: tosURL,
      name: 'tiger.png',
      media_type: 'image/png',
      size: 2550411,
      width: 1024,
      height: 1024,
      sha256: 'abc',
    }))

    const uploaded = await uploadEvaluationImageFromURL(
      space,
      ' https://dashscope.oss-cn-beijing.aliyuncs.com/images/tiger.png ',
      { importURL: importMock },
    )

    expect(importMock).toHaveBeenCalledWith(space, 'https://dashscope.oss-cn-beijing.aliyuncs.com/images/tiger.png')
    expect(uploaded.url).toBe(tosURL)
  })

  it('reports actionable error when server rejects disallowed or unreachable image URL', async () => {
    await expect(
      uploadEvaluationImageFromURL('aaaaaaaaaaaaaaaa', 'http://169.254.169.254/latest/meta-data/', {
        importURL: async () => { throw new Error('Invalid request') },
      }),
    ).rejects.toThrow('不被允许')

    await expect(
      uploadEvaluationImageFromURL('aaaaaaaaaaaaaaaa', 'https://example.com/missing.png', {
        importURL: async () => { throw new Error('Unable to fetch a valid image from the provided URL') },
      }),
    ).rejects.toThrow('无法拉取并转存')
  })

  it('deduplicates and transloads external image URLs across dataset cases', async () => {
    const space = 'aaaaaaaaaaaaaaaa'
    const existingSpaceURL = `/api/v1/spaces/${space}/evaluation/images/11111111-2222-3333-4444-555555555555.png`
    const newTosURL = `/api/v1/spaces/${space}/evaluation/images/22222222-3333-4444-5555-666666666666.png`
    const cases = [
      makeCase([
        makeTurn('第一轮', [existingSpaceURL, 'https://dashscope.oss-cn-beijing.aliyuncs.com/images/tiger.png']),
        makeTurn('第二轮', ['https://dashscope.oss-cn-beijing.aliyuncs.com/images/tiger.png']),
      ]),
    ]
    const uploader = vi.fn(async () => newTosURL)
    const progress: Array<[number, number]> = []

    const result = await transloadDatasetImages(space, cases, {
      uploadFromURL: uploader,
      onProgress: (done, total) => progress.push([done, total]),
    })

    expect(uploader).toHaveBeenCalledTimes(1)
    expect(result.transloadedCount).toBe(1)
    expect(turnImages(result.cases[0], 0)).toEqual([existingSpaceURL, newTosURL])
    expect(turnImages(result.cases[0], 1)).toEqual([newTosURL])
    expect(progress).toEqual([[0, 1], [1, 1]])
  })
})
