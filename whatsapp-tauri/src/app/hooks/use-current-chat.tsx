import { useContext } from "react";
import {
  CurrentChatContext,
  CurrentChatSelectionContext,
} from "../context/current-chat-provider";

export const useCurrentChat = () => {
  const ctx = useContext(CurrentChatContext);

  if (!ctx) {
    throw new Error("useCurrentChat must be used within a CurrentChatProvider");
  }
  return ctx;
};

export const useCurrentChatSelection = () => {
  const ctx = useContext(CurrentChatSelectionContext);

  if (!ctx) {
    throw new Error("useCurrentChatSelection must be used within a CurrentChatProvider");
  }
  return ctx;
};
