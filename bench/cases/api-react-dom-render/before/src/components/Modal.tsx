import type { ReactNode } from "react";
import { createPortal } from "react-dom";

type Props = { open: boolean; title: string; onClose: () => void; children: ReactNode };

export function Modal({ open, title, onClose, children }: Props) {
  if (!open) return null;
  return createPortal(
    <div role="dialog" aria-modal="true" aria-label={title} className="modal">
      <button type="button" onClick={onClose} aria-label="Close">×</button>
      {children}
    </div>,
    document.body,
  );
}
