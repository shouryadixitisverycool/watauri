import { createContext, PropsWithChildren, useCallback, useEffect, useMemo, useState } from "react";
import { BackendProfile, getBackendProfile } from "../backend";

export type Profile = {
  id: string;
  name: string;
  blueTickEnabled: boolean;
  readReceiptsEnabled: boolean;
  avatarUrl: string;
};

export const ProfileContext = createContext<
  | undefined
  | {
      profile: Profile;
      isLoading: boolean;
      setReadReceiptsEnabled: (enabled: boolean) => void;
    }
>(undefined);

const READ_RECEIPTS_KEY = "read-receipts-enabled";

const FALLBACK_PROFILE: Profile = {
  id: "me",
  name: "Me",
  blueTickEnabled: true,
  readReceiptsEnabled: true,
  avatarUrl: "",
};

function readInitialReceipts(): boolean {
  if (typeof window === "undefined") return true;
  const stored = localStorage.getItem(READ_RECEIPTS_KEY);
  return stored === null ? true : stored === "true";
}

export default function ProfileProvider({
  children,
  initialProfile,
}: PropsWithChildren<{ initialProfile?: BackendProfile }>) {
  const [value, setValue] = useState(() => ({
    profile: {
      ...FALLBACK_PROFILE,
      id: initialProfile?.id || FALLBACK_PROFILE.id,
      name: initialProfile?.pushName || FALLBACK_PROFILE.name,
      readReceiptsEnabled: readInitialReceipts(),
    },
    isLoading: !initialProfile,
  }));

  const setReadReceiptsEnabled = useCallback((enabled: boolean) => {
    localStorage.setItem(READ_RECEIPTS_KEY, String(enabled));
    setValue((current) => ({
      ...current,
      profile: { ...current.profile, readReceiptsEnabled: enabled },
    }));
  }, []);

  useEffect(() => {
    if (initialProfile) {
      setValue((current) => {
        const nextId = initialProfile.id || FALLBACK_PROFILE.id;
        const nextName = initialProfile.pushName || FALLBACK_PROFILE.name;
        if (current.profile.id === nextId && current.profile.name === nextName && !current.isLoading) {
          return current;
        }
        return {
          profile: { ...current.profile, id: nextId, name: nextName },
          isLoading: false,
        };
      });
      return;
    }

    const controller = new AbortController();
    getBackendProfile(controller.signal)
      .then(({ id, pushName }) =>
        setValue((current) => ({
          profile: {
            ...current.profile,
            id: id || FALLBACK_PROFILE.id,
            name: pushName || FALLBACK_PROFILE.name,
          },
          isLoading: false,
        }))
      )
      .catch(() => {
        if (!controller.signal.aborted) {
          setValue((current) => ({ ...current, isLoading: false }));
        }
      });
    return () => controller.abort();
  }, [initialProfile]);

  const contextValue = useMemo(
    () => ({ ...value, setReadReceiptsEnabled }),
    [value, setReadReceiptsEnabled]
  );

  return (
    <ProfileContext.Provider value={contextValue}>
      {children}
    </ProfileContext.Provider>
  );
}
