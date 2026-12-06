import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react"
import { Terminal as XTerm, type ITheme } from "@xterm/xterm"
import { FitAddon } from "@xterm/addon-fit"

import { commandEnded, resize, socketUrl } from "./protocol"

export type TerminalProps = {
  /** The WebSocket of computer.TerminalHandler: ws: or wss:, or a path, which is from the page's origin. */
  url: string
  className?: string
  /** Called when a command at the prompt ends, with its exit code: 130 for one ended by Ctrl-C. */
  onCommandEnd?: (exitCode: number) => void
  /** Colours over those of its CSS, such as the ANSI palette's; kept as one object while they hold. */
  theme?: ITheme
}

// The colours its CSS gives the Terminal, as terminal.css's probe holds them: background, text, cursor, selection.
function cssOf(probe: HTMLElement): string[] {
  const s = getComputedStyle(probe)
  return [s.backgroundColor, s.color, s.borderTopColor, s.borderBottomColor]
}

function themeOf([background, foreground, cursor, selection]: string[]): ITheme {
  return {
    background: rgba(background),
    foreground: rgba(foreground),
    cursor: rgba(cursor),
    cursorAccent: rgba(background),
    selectionBackground: rgba(selection),
  }
}

// A CSS colour as rgba(), which xterm.js reads in any alpha: the browser gives oklch() or color() as a theme writes
// it, and xterm.js reads those only opaque.
let pixel: CanvasRenderingContext2D | null | undefined
function rgba(color: string): string {
  pixel ??= document.createElement("canvas").getContext("2d", { willReadFrequently: true })
  if (!pixel) return color
  pixel.clearRect(0, 0, 1, 1)
  pixel.fillStyle = color
  pixel.fillRect(0, 0, 1, 1)
  const [r, g, b, a] = pixel.getImageData(0, 0, 1, 1).data
  return `rgba(${r}, ${g}, ${b}, ${+(a / 255).toFixed(3)})`
}

/** Terminal is a computer's prompt in the page: it fills its parent, and when the connection closes offers to connect
 * again, which it does only when asked. It draws in its CSS's colours, the --terminal-* properties, which default to
 * the theme's --background, --foreground and --primary, and follows them as they change. Its styles are in
 * "@lakeshore-labs/computer-react/terminal.css": import it once. */
export function Terminal({ url, className, onCommandEnd, theme: given }: TerminalProps) {
  const parent = useRef<HTMLDivElement>(null)
  const ended = useRef(onCommandEnd)
  const [connection, setConnection] = useState(0) // a new one connects again
  const [closed, setClosed] = useState(false)
  const probe = useRef<HTMLSpanElement>(null)
  const [css, setCss] = useState<ITheme>({})
  const term = useRef<XTerm | null>(null)

  useEffect(() => {
    ended.current = onCommandEnd
  }, [onCommandEnd])

  useLayoutEffect(() => {
    const element = probe.current
    const root = element?.parentElement
    if (!element || !root) return
    // The signals below overlap, and some fire on every frame of a drag, so the colours are converted, and the
    // terminal drawn again, only when the browser's own differ.
    let was = ""
    const read = () => {
      const now = cssOf(element)
      if (now.join() === was) return
      was = now.join()
      setCss(themeOf(now))
    }
    read()
    // The probe's transition ends on any change of its colours, read then and not as it starts, when it still holds
    // the old ones.
    element.addEventListener("transitionend", read)
    // No transition runs where a host turns transitions off, or for a change made while the terminal was not shown:
    // any attribute changed above it (a class, a style, a data-theme), and its being shown again, are read too.
    const changed = new MutationObserver(read)
    for (let e: Element | null = root.parentElement; e; e = e.parentElement) changed.observe(e, { attributes: true })
    const sized = new ResizeObserver(read)
    sized.observe(root)
    return () => {
      element.removeEventListener("transitionend", read)
      changed.disconnect()
      sized.disconnect()
    }
  }, [])
  const colors = useMemo(() => ({ ...css, ...given }), [css, given])
  // The colours a terminal is made in, on reconnecting; the first is made before its CSS is read and takes it then.
  const shown = useRef(colors)
  useEffect(() => {
    shown.current = colors
    if (term.current) term.current.options.theme = colors
  }, [colors])

  useEffect(() => {
    const element = parent.current
    if (!element) return
    const xterm = new XTerm({
      cursorBlink: true,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, "Liberation Mono", monospace',
      fontSize: 13,
      theme: shown.current,
    })
    const fit = new FitAddon()
    xterm.loadAddon(fit)
    xterm.open(element)
    term.current = xterm

    const socket = new WebSocket(socketUrl(url, window.location))
    socket.binaryType = "arraybuffer"
    const open = () => socket.readyState === WebSocket.OPEN
    const encoder = new TextEncoder()
    const refit = () => {
      if (element.clientWidth > 0 && element.clientHeight > 0) fit.fit()
    }
    socket.onopen = () => {
      refit()
      socket.send(resize(xterm.cols, xterm.rows))
      xterm.focus()
    }
    socket.onmessage = (event) => {
      if (event.data instanceof ArrayBuffer) xterm.write(new Uint8Array(event.data))
    }
    socket.onclose = () => setClosed(true)
    const typed = xterm.onData((data) => {
      if (open()) socket.send(encoder.encode(data))
    })
    const resized = xterm.onResize(({ cols, rows }) => {
      if (open()) socket.send(resize(cols, rows))
    })
    const mark = xterm.parser.registerOscHandler(133, (data) => {
      const code = commandEnded(data)
      if (code !== undefined) ended.current?.(code)
      return true
    })
    const sized = new ResizeObserver(refit)
    sized.observe(element)

    return () => {
      sized.disconnect()
      typed.dispose()
      resized.dispose()
      mark.dispose()
      socket.onclose = null
      socket.close()
      term.current = null
      xterm.dispose()
    }
  }, [url, connection])

  return (
    <div className={className ? `computer-terminal ${className}` : "computer-terminal"} style={{ width: "100%", height: "100%" }}>
      <span ref={probe} className="computer-terminal-colors" aria-hidden="true" />
      <div ref={parent} style={{ position: "absolute", inset: 4 }} />
      {closed && (
        <div className="computer-terminal-closed">
          <span>Disconnected</span>
          <button
            type="button"
            onClick={() => {
              setClosed(false)
              setConnection((n) => n + 1)
            }}
          >
            Reconnect
          </button>
        </div>
      )}
    </div>
  )
}
