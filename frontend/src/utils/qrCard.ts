// Canvas drawing for one export card. Kept separate from the modal so the
// layout, palette and text-fitting rules are in one place and can be reviewed
// against the approved sample. All coordinates are in the 720x860 design space;
// callers scale the context for a crisp 2x PNG.

export const QR_CARD_WIDTH = 720
export const QR_CARD_HEIGHT = 860
export const QR_CARD_SCALE = 2

export const QR_CARD_COLORS = {
  header: '#00361E',
  name: '#FF4345',
  protocol: '#D4EAD3',
  surface: '#FCFCFC',
  footer: '#C2E2C1',
  divider: '#B8DCBA',
  label: '#3F5A49',
  value: '#063C2B',
} as const

const FONT_FAMILY = '"PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", "Noto Sans CJK SC", "Helvetica Neue", Arial, sans-serif'

export interface QrCardData {
  name: string
  protocol: string
  serviceCode: string
  port: number | string
  serviceLabel: string
  portLabel: string
}

const fitFont = (ctx: CanvasRenderingContext2D, text: string, maxWidth: number, weight: string, start: number, minimum: number): number => {
  let size = start
  while (size > minimum) {
    ctx.font = `${weight} ${size}px ${FONT_FAMILY}`
    if (ctx.measureText(text).width <= maxWidth) break
    size -= 1
  }
  ctx.font = `${weight} ${size}px ${FONT_FAMILY}`
  return size
}

const truncate = (ctx: CanvasRenderingContext2D, text: string, maxWidth: number): string => {
  if (ctx.measureText(text).width <= maxWidth) return text
  let value = text
  while (value.length > 1 && ctx.measureText(`${value}…`).width > maxWidth) value = value.slice(0, -1)
  return `${value}…`
}

export const drawQrCard = (
  ctx: CanvasRenderingContext2D,
  qr: CanvasImageSource,
  data: QrCardData,
): void => {
  const width = QR_CARD_WIDTH
  const headerHeight = 173
  const footerTop = 715
  const padding = 48

  // Header
  ctx.fillStyle = QR_CARD_COLORS.header
  ctx.fillRect(0, 0, width, headerHeight)
  ctx.textBaseline = 'alphabetic'

  const name = data.name || ''
  const nameSize = fitFont(ctx, name, width - padding * 2, '700', 44, 22)
  ctx.font = `700 ${nameSize}px ${FONT_FAMILY}`
  ctx.fillStyle = QR_CARD_COLORS.name
  ctx.fillText(truncate(ctx, name, width - padding * 2), padding, 88)

  const protocol = (data.protocol || '').toUpperCase()
  fitFont(ctx, protocol, width - padding * 2, '600', 26, 16)
  ctx.fillStyle = QR_CARD_COLORS.protocol
  ctx.fillText(protocol, padding, 136)

  // QR area: a white field with the code centered, keeping its quiet zone.
  ctx.fillStyle = QR_CARD_COLORS.surface
  ctx.fillRect(0, headerHeight, width, footerTop - headerHeight)
  const qrSize = 460
  ctx.drawImage(qr, (width - qrSize) / 2, 190, qrSize, qrSize)

  // Footer: two equal columns.
  ctx.fillStyle = QR_CARD_COLORS.footer
  ctx.fillRect(0, footerTop, width, QR_CARD_HEIGHT - footerTop)
  ctx.fillStyle = QR_CARD_COLORS.divider
  ctx.fillRect(width / 2 - 1, footerTop, 2, QR_CARD_HEIGHT - footerTop)

  ctx.textAlign = 'left'
  ctx.fillStyle = QR_CARD_COLORS.label
  ctx.font = `500 22px ${FONT_FAMILY}`
  ctx.fillText(data.serviceLabel, padding, footerTop + 48)
  ctx.fillText(data.portLabel, width / 2 + padding, footerTop + 48)

  ctx.fillStyle = QR_CARD_COLORS.value
  ctx.font = `700 34px ${FONT_FAMILY}`
  ctx.fillText(data.serviceCode || '—', padding, footerTop + 100)
  ctx.fillText(String(data.port ?? ''), width / 2 + padding, footerTop + 100)
}
