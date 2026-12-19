declare const __MASS_ICP_NUMBER__: string

export const DEFAULT_ICP_PLACEHOLDER = '备案号待配置'
export const ICP_FILING_URL = 'https://beian.miit.gov.cn/'

export function getICPDisplay(raw?: string): { text: string; configured: boolean } {
  const source = raw !== undefined ? raw : typeof __MASS_ICP_NUMBER__ === 'string' ? __MASS_ICP_NUMBER__ : ''
  const value = source.trim()
  if (value) return { text: value, configured: true }
  return { text: DEFAULT_ICP_PLACEHOLDER, configured: false }
}
