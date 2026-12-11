import { Portal, Snackbar } from '@mui/material';
import { createContext, useCallback, useContext, useState, type ReactNode } from 'react';

const ToastContext = createContext<(text: string) => void>(() => {});

export const useToast = () => useContext(ToastContext);

export function ToastProvider({ children }: { children: ReactNode }) {
  const [toast, setToast] = useState<{ text: string; key: number }>();
  const show = useCallback((text: string) => setToast(previous => ({ text, key: (previous?.key ?? 0) + 1 })), []);
  return <ToastContext.Provider value={show}>
    {children}
    {/* Mounted only while shown, so an open modal dialog does not hide it from assistive technology. */}
    {toast && <Portal>
      <Snackbar key={toast.key} open autoHideDuration={5000} message={toast.text} anchorOrigin={{ vertical: 'bottom', horizontal: 'center' }}
        onClose={(_, reason) => { if (reason !== 'clickaway') setToast(undefined); }}
        slotProps={{ content: { role: 'status', 'aria-live': 'polite', 'data-toast': true } as object }} />
    </Portal>}
  </ToastContext.Provider>;
}
