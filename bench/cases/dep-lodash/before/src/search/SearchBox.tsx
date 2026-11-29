import { useMemo, useState } from "react";
import debounce from "lodash-es/debounce";

type Props = { onSearch: (query: string) => void };

export function SearchBox({ onSearch }: Props) {
  const [value, setValue] = useState("");
  const search = useMemo(() => debounce(onSearch, 250), [onSearch]);

  return (
    <input
      type="search"
      aria-label="Search products"
      value={value}
      onChange={(e) => {
        setValue(e.target.value);
        search(e.target.value.trim());
      }}
    />
  );
}
