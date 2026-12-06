import { APIError, request, type Schema } from '../../lib/api'
import {
  MAX_IMAGE_UPLOAD_BYTES,
  collectExternalImageURLs,
  isExternalHttpImageURL,
  replaceDatasetImageURLs,
  type DatasetCase,
} from './datasetImport'

export type EvaluationImage = Schema['EvaluationImage']

export const IMAGE_ACCEPT = 'image/jpeg,image/png,image/webp,image/gif'

const IMAGE_MEDIA_TYPES = new Set(['image/jpeg', 'image/png', 'image/webp', 'image/gif'])
const IMAGE_EXT_MEDIA_TYPES: Record<string, string> = {
  jpg: 'image/jpeg',
  jpeg: 'image/jpeg',
  png: 'image/png',
  webp: 'image/webp',
  gif: 'image/gif',
}
const MEDIA_TYPE_EXT: Record<string, string> = {
  'image/jpeg': 'jpg',
  'image/png': 'png',
  'image/webp': 'webp',
  'image/gif': 'gif',
}

export function sniffImageMediaType(bytes: Uint8Array): string {
  if (bytes.length >= 3 && bytes[0] === 0xff && bytes[1] === 0xd8 && bytes[2] === 0xff) {
    return 'image/jpeg'
  }
  if (
    bytes.length >= 8
    && bytes[0] === 0x89 && bytes[1] === 0x50 && bytes[2] === 0x4e && bytes[3] === 0x47
    && bytes[4] === 0x0d && bytes[5] === 0x0a && bytes[6] === 0x1a && bytes[7] === 0x0a
  ) {
    return 'image/png'
  }
  if (
    bytes.length >= 6
    && bytes[0] === 0x47 && bytes[1] === 0x49 && bytes[2] === 0x46 && bytes[3] === 0x38
    && (bytes[4] === 0x37 || bytes[4] === 0x39) && bytes[5] === 0x61
  ) {
    return 'image/gif'
  }
  if (
    bytes.length >= 12
    && bytes[0] === 0x52 && bytes[1] === 0x49 && bytes[2] === 0x46 && bytes[3] === 0x46
    && bytes[8] === 0x57 && bytes[9] === 0x45 && bytes[10] === 0x42 && bytes[11] === 0x50
  ) {
    return 'image/webp'
  }
  return ''
}

export function resolveImageMediaType(file: Pick<File, 'name' | 'type'>, bytes?: Uint8Array): string {
  const raw = file.type.split(';')[0]?.trim().toLowerCase() ?? ''
  if (raw === 'image/jpg') return 'image/jpeg'
  if (IMAGE_MEDIA_TYPES.has(raw)) return raw
  const ext = file.name.split('.').at(-1)?.toLowerCase() ?? ''
  if (IMAGE_EXT_MEDIA_TYPES[ext]) return IMAGE_EXT_MEDIA_TYPES[ext]
  if (bytes) return sniffImageMediaType(bytes)
  return ''
}

function encodeBase64(bytes: Uint8Array): string {
  let binary = ''
  for (let i = 0; i < bytes.length; i += 32768) {
    binary += String.fromCharCode(...bytes.subarray(i, i + 32768))
  }
  return btoa(binary)
}

export async function uploadEvaluationImage(space: string, file: File): Promise<EvaluationImage> {
  if (file.size === 0 || file.size > MAX_IMAGE_UPLOAD_BYTES) {
    throw new Error(`图片「${file.name || '未命名'}」大小无效或超过 20 MB 上传上限`)
  }
  const bytes = new Uint8Array(await file.arrayBuffer())
  const mediaType = resolveImageMediaType(file, bytes)
  if (!mediaType) throw new Error('仅支持 JPG、PNG、WebP、GIF 图片')
  const ext = MEDIA_TYPE_EXT[mediaType] ?? 'png'
  return request<EvaluationImage>(`/spaces/${space}/evaluation/images`, 'POST', {
    name: file.name || `image.${ext}`,
    media_type: mediaType,
    content_base64: encodeBase64(bytes),
  })
}

export async function uploadEvaluationImageFromURL(
  space: string,
  rawURL: string,
  deps?: {
    importURL?: (space: string, url: string) => Promise<EvaluationImage>
  },
): Promise<EvaluationImage> {
  const trimmed = rawURL.trim()
  if (!isExternalHttpImageURL(trimmed)) {
    throw new Error('请输入有效的 http/https 图片链接')
  }
  const importFn = deps?.importURL ?? ((targetSpace: string, targetURL: string) =>
    request<EvaluationImage>(`/spaces/${targetSpace}/evaluation/images/import-url`, 'POST', { url: targetURL })
  )
  try {
    return await importFn(space, trimmed)
  } catch (err) {
    if (err instanceof APIError && err.code === 'invalid_request') {
      throw new Error('该图片链接不被允许（仅支持公网 http/https 80/443 链接；内网图片请下载后通过「上传图片」添加）', { cause: err })
    }
    const detail = err instanceof Error ? err.message : ''
    if (detail.includes('Invalid request') || detail.includes('invalid_request')) {
      throw new Error('该图片链接不被允许（仅支持公网 http/https 80/443 链接；内网图片请下载后通过「上传图片」添加）', { cause: err })
    }
    throw new Error('无法拉取并转存该图片链接（仅支持可公开访问的 JPG/PNG/WebP/GIF 图片且 ≤ 20 MB）；如为私有图片请下载后通过「上传图片」添加', { cause: err })
  }
}

export async function transloadDatasetImages(
  space: string,
  cases: DatasetCase[],
  options?: {
    uploadFromURL?: (url: string) => Promise<string>
    concurrency?: number
    onProgress?: (done: number, total: number) => void
  },
): Promise<{ cases: DatasetCase[]; transloadedCount: number }> {
  const externalURLs = collectExternalImageURLs(cases)
  if (externalURLs.length === 0) {
    return { cases, transloadedCount: 0 }
  }
  const uploadURL = options?.uploadFromURL ?? (async (url: string) => (await uploadEvaluationImageFromURL(space, url)).url)
  const concurrency = Math.max(1, Math.min(options?.concurrency ?? 4, externalURLs.length))
  const replacements = new Map<string, string>()
  let nextIndex = 0
  let done = 0
  let firstError: Error | null = null

  options?.onProgress?.(0, externalURLs.length)

  const worker = async () => {
    while (true) {
      if (firstError) return
      const current = nextIndex++
      if (current >= externalURLs.length) return
      const url = externalURLs[current]
      try {
        const tosURL = await uploadURL(url)
        replacements.set(url, tosURL)
        done++
        options?.onProgress?.(done, externalURLs.length)
      } catch (err) {
        if (!firstError) {
          const reason = err instanceof Error ? err.message : '未知错误'
          firstError = new Error(`外部图片转存 TOS 失败（${url}）：${reason}`)
        }
        return
      }
    }
  }

  await Promise.all(Array.from({ length: concurrency }, () => worker()))
  if (firstError) throw firstError
  return {
    cases: replaceDatasetImageURLs(cases, replacements),
    transloadedCount: replacements.size,
  }
}
