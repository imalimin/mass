import { getICPDisplay, ICP_FILING_URL } from '../lib/icp'

export function IcpFooter({ className }: { className?: string }) {
  const { text, configured } = getICPDisplay()
  return (
    <footer className={className ? `icp-footer ${className}` : 'icp-footer'} aria-label="备案信息">
      {configured ? (
        <a href={ICP_FILING_URL} target="_blank" rel="noopener noreferrer">{text}</a>
      ) : (
        <span className="icp-placeholder">{text}</span>
      )}
    </footer>
  )
}
